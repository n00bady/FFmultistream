package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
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
