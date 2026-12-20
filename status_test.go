package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testOrigin(id string) Origin {
	return Origin{
		ID:  id,
		URL: "rtmp://127.0.0.1:1935/live",
		Destinations: []Destination{{
			RTMP:    "rtmp://example.com/live",
			Key:     "key",
			Enabled: true,
		}},
	}
}

func assertFFmpegState(t *testing.T, state *AppState, want string) {
	t.Helper()
	if got := state.FFmpegStatus(); got.State != want {
		t.Fatalf("ffmpeg state = %q, want %q", got.State, want)
	}
}

func TestIsFFmpegInputReady(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"Input #0, flv, from 'rtmp://0.0.0.0:1935/test':", true},
		{"  Input #0, flv", true},
		{"Output #0, flv, to 'rtmp://example.com/live':", false},
		{"Stream #0:0: Video: h264", false},
		{"", false},
	}
	for _, c := range cases {
		if got := isFFmpegInputReady(c.line); got != c.want {
			t.Errorf("isFFmpegInputReady(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestFFmpegStatusLifecycle(t *testing.T) {
	state := newAppState(Config{Origins: []Origin{testOrigin("o1")}})
	assertFFmpegState(t, state, "stopped")

	if _, _, _, err := state.BeginRun("o1"); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	assertFFmpegState(t, state, "waiting")

	state.MarkFFmpegRunning("o1")
	assertFFmpegState(t, state, "running")

	state.MarkStopped("o1")
	assertFFmpegState(t, state, "stopped")

	state.MarkFFmpegError("o1", "boom")
	status := state.FFmpegStatus()
	if status.State != "error" || status.Detail != "boom" {
		t.Fatalf("error status = %#v", status)
	}

	// The MarkStopped call that follows a process exit must not hide an
	// ffmpeg error.
	state.MarkStopped("o1")
	assertFFmpegState(t, state, "error")
}

func TestFFmpegStatusPriority(t *testing.T) {
	state := newAppState(Config{Origins: []Origin{testOrigin("a"), testOrigin("b")}})

	if _, _, _, err := state.BeginRun("a"); err != nil {
		t.Fatalf("BeginRun(a): %v", err)
	}
	if _, _, _, err := state.BeginRun("b"); err != nil {
		t.Fatalf("BeginRun(b): %v", err)
	}
	state.MarkFFmpegRunning("b")
	assertFFmpegState(t, state, "running")

	state.MarkFFmpegError("a", "failed")
	status := state.FFmpegStatus()
	if status.State != "error" || status.Detail != "failed" {
		t.Fatalf("aggregate status = %#v, want error with detail", status)
	}
}

func TestFFmpegStatusEndpoint(t *testing.T) {
	state := newAppState(Config{Origins: []Origin{testOrigin("o1")}})
	if _, _, _, err := state.BeginRun("o1"); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	state.MarkFFmpegRunning("o1")

	tpl, err := loadTemplates()
	if err != nil {
		t.Fatalf("loadTemplates: %v", err)
	}
	srv := newServer(state, tpl)
	defer srv.Close()

	req := httptest.NewRequest(http.MethodGet, "/ffmpeg/status", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: srv.createSession()})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var got FFmpegStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if got.State != "running" || got.Label != "Running" {
		t.Fatalf("status = %#v, want running", got)
	}
}

func TestIndexRendersOriginStateHooks(t *testing.T) {
	tpl, err := loadTemplates()
	if err != nil {
		t.Fatalf("loadTemplates: %v", err)
	}
	view := OriginView{
		ID:       "o1",
		URL:      "rtmp://127.0.0.1:1935/live",
		Running:  true,
		Stopping: true,
	}
	var buf bytes.Buffer
	if err := tpl.index.ExecuteTemplate(&buf, "base", indexView{baseView: baseView{
		NavActive: "home",
		Origins:   []OriginView{view},
		FFmpeg:    FFmpegStatus{State: "running", Label: "Running"},
	}}); err != nil {
		t.Fatalf("render index: %v", err)
	}
	for _, want := range []string{
		`data-origin-id="o1"`,
		`data-origin-badge`,
		`badge stopping`,
		`Stopping…`,
		`data-origin-action`,
		`data-start-url="/origins/o1/start"`,
		`data-stop-url="/origins/o1/stop"`,
		`disabled`,
	} {
		if !bytes.Contains(buf.Bytes(), []byte(want)) {
			t.Errorf("index missing %q", want)
		}
	}
}

func TestFFmpegWaitingAfterInputEnds(t *testing.T) {
	state := newAppState(Config{Origins: []Origin{testOrigin("o1")}})
	if _, _, _, err := state.BeginRun("o1"); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	state.MarkFFmpegRunning("o1")
	assertFFmpegState(t, state, "running")

	state.MarkFFmpegWaiting("o1")
	assertFFmpegState(t, state, "waiting")

	// A stop that is already in progress must not be overwritten by the
	// restart path.
	state.StopOrigin("o1")
	state.MarkFFmpegWaiting("o1")
	view, _ := state.OriginView("o1")
	if !view.Stopping {
		t.Fatalf("origin view = %#v, want stopping", view)
	}
}

func TestOriginStoppingState(t *testing.T) {
	state := newAppState(Config{Origins: []Origin{testOrigin("o1")}})
	if _, _, _, err := state.BeginRun("o1"); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	state.MarkFFmpegRunning("o1")

	if done := state.StopOrigin("o1"); done == nil {
		t.Fatal("StopOrigin returned nil done channel")
	}
	// The process is still alive, so the aggregate status must stay running
	// until markStopped runs.
	assertFFmpegState(t, state, "running")
	view, ok := state.OriginView("o1")
	if !ok || !view.Running || !view.Stopping {
		t.Fatalf("origin view = %#v, want running and stopping", view)
	}

	state.MarkStopped("o1")
	view, _ = state.OriginView("o1")
	if view.Running || view.Stopping {
		t.Fatalf("origin view = %#v, want stopped", view)
	}
	assertFFmpegState(t, state, "stopped")
}

func TestOriginsStatusEndpoint(t *testing.T) {
	state := newAppState(Config{Origins: []Origin{testOrigin("o1")}})
	if _, _, _, err := state.BeginRun("o1"); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	state.MarkFFmpegRunning("o1")
	state.StopOrigin("o1")

	tpl, err := loadTemplates()
	if err != nil {
		t.Fatalf("loadTemplates: %v", err)
	}
	srv := newServer(state, tpl)
	defer srv.Close()
	session := srv.createSession()

	getStatuses := func() []OriginStatus {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/origins/status", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		var got []OriginStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode statuses: %v", err)
		}
		return got
	}

	got := getStatuses()
	if len(got) != 1 || got[0].ID != "o1" || !got[0].Running || !got[0].Stopping {
		t.Fatalf("statuses = %#v, want running+stopping", got)
	}

	state.MarkStopped("o1")
	got = getStatuses()
	if len(got) != 1 || got[0].Running || got[0].Stopping {
		t.Fatalf("statuses = %#v, want stopped", got)
	}
}

func TestStopStreamWaitsForOriginToExit(t *testing.T) {
	state := newAppState(Config{Origins: []Origin{testOrigin("o1")}})
	if _, _, _, err := state.BeginRun("o1"); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}

	tpl, err := loadTemplates()
	if err != nil {
		t.Fatalf("loadTemplates: %v", err)
	}
	srv := newServer(state, tpl)
	defer srv.Close()
	session := srv.createSession()

	postStop := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/origins/o1/stop", nil)
		req.Header.Set("Origin", "http://"+req.Host)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- postStop() }()

	select {
	case rec := <-done:
		t.Fatalf("stop handler returned before ffmpeg exited (status %d)", rec.Code)
	case <-time.After(150 * time.Millisecond):
	}
	if !state.OriginRunning("o1") {
		t.Fatal("origin stopped before markStopped")
	}

	state.MarkStopped("o1")
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stop handler did not return after ffmpeg exited")
	}
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("stop status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/?msg=stopped" {
		t.Fatalf("stop redirect = %q, want /?msg=stopped", loc)
	}

	// A second Stop from a stale tab should be a no-op success.
	rec = postStop()
	if loc := rec.Header().Get("Location"); loc != "/?msg=stopped" {
		t.Fatalf("second stop redirect = %q, want /?msg=stopped", loc)
	}
}

func TestHeaderRendersFFmpegStatus(t *testing.T) {
	tpl, err := loadTemplates()
	if err != nil {
		t.Fatalf("loadTemplates: %v", err)
	}
	status := FFmpegStatus{
		State:  "waiting",
		Label:  "Waiting for OBS",
		Detail: "FFmpeg is listening for the OBS stream.",
	}

	var buf bytes.Buffer
	if err := tpl.index.ExecuteTemplate(&buf, "base", indexView{baseView: baseView{
		NavActive: "home",
		FFmpeg:    status,
	}}); err != nil {
		t.Fatalf("render index: %v", err)
	}
	for _, want := range []string{
		`class="brand"`,
		`id="ffmpeg-status"`,
		`badge ffmpeg-status waiting`,
		`Waiting for OBS`,
		`data-live="true"`,
	} {
		if !bytes.Contains(buf.Bytes(), []byte(want)) {
			t.Errorf("header missing %q", want)
		}
	}

	buf.Reset()
	if err := tpl.login.ExecuteTemplate(&buf, "base", loginView{
		NavActive: "login",
		FFmpeg:    status,
	}); err != nil {
		t.Fatalf("render login: %v", err)
	}
	if !bytes.Contains(buf.Bytes(), []byte(`id="ffmpeg-status"`)) {
		t.Error("login header missing ffmpeg status")
	}
	if bytes.Contains(buf.Bytes(), []byte(`data-live="true"`)) {
		t.Error("login header should not poll the authenticated status endpoint")
	}
}
