package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestNormalizeTwitchChannel(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"ninja", "ninja"},
		{"#Ninja", "ninja"},
		{"twitch.tv/Ninja", "ninja"},
		{"https://www.twitch.tv/ninja?foo=bar", "ninja"},
		{"  Some_Channel  ", "some_channel"},
		{"", ""},
		{"bad channel!", ""},
		{"https://example.com/ninja", ""},
	}
	for _, c := range cases {
		if got := normalizeTwitchChannel(c.in); got != c.want {
			t.Errorf("normalizeTwitchChannel(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestNormalizeKickChannel(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"xqc", "xqc"},
		{"@XQC", "xqc"},
		{"kick.com/Ninja", "ninja"},
		{"https://www.kick.com/some-channel_1?foo=bar", "some-channel_1"},
		{"https://kick.com/xqc/", "xqc"},
		{"", ""},
		{"bad channel!", ""},
		{"https://example.com/xqc", ""},
		{"kick.com", ""},
	}
	for _, c := range cases {
		if got := normalizeKickChannel(c.in); got != c.want {
			t.Errorf("normalizeKickChannel(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseKickMessage(t *testing.T) {
	raw := []byte(`{
		"id":"msg-1",
		"content":"hello [emote:1082560:xqcHead]",
		"created_at":"2026-12-11T22:10:24+00:00",
		"sender":{
			"username":"Alice",
			"slug":"alice",
			"identity":{
				"color":"#FFD899",
				"badges":[{"type":"subscriber"}],
				"badges_v2":[{"name":"moderator","badge_type":"global"}]
			}
		}
	}`)

	msg, ok := parseKickMessage(raw, nil)
	if !ok {
		t.Fatal("expected Kick message to parse")
	}
	if msg.Platform != "kick" || msg.Author != "Alice" || msg.Color != "#FFD899" {
		t.Errorf("unexpected message: %#v", msg)
	}
	if !msg.Mod || !msg.Sub {
		t.Errorf("badges not detected: mod=%v sub=%v", msg.Mod, msg.Sub)
	}
	if msg.Time != "2026-12-11T22:10:24Z" {
		t.Errorf("time = %q", msg.Time)
	}
	if len(msg.Parts) != 2 || msg.Parts[0].Text != "hello " {
		t.Fatalf("parts = %#v", msg.Parts)
	}
	if msg.Parts[1].Type != "emote" || msg.Parts[1].Name != "xqcHead" {
		t.Errorf("emote part = %#v", msg.Parts[1])
	}
	if want := kickEmoteBase + "1082560/fullsize"; msg.Parts[1].URL != want {
		t.Errorf("emote URL = %q, want %q", msg.Parts[1].URL, want)
	}

	if _, ok := parseKickMessage([]byte(`{"content":"   "}`), nil); ok {
		t.Error("blank Kick messages should be skipped")
	}
}

func TestOverlayTheme(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "default"},
		{"default", "default"},
		{"BUBBLES", "bubbles"},
		{" terminal ", "terminal"},
		{"unknown", "default"},
	}
	for _, c := range cases {
		if got := normalizeOverlayTheme(c.in); got != c.want {
			t.Errorf("normalizeOverlayTheme(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	if !validOverlayTheme("") || !validOverlayTheme("bubbles") || !validOverlayTheme("terminal") || !validOverlayTheme("default") {
		t.Error("expected known themes to be valid")
	}
	if validOverlayTheme("unknown") {
		t.Error("unknown theme should be invalid")
	}
}

func TestNormalizeYouTubeVideoID(t *testing.T) {
	const id = "dQw4w9WgXcQ"
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{id, id, false},
		{"https://www.youtube.com/watch?v=" + id, id, false},
		{"https://youtu.be/" + id, id, false},
		{"https://www.youtube.com/live/" + id + "?feature=share", id, false},
		{"https://www.youtube.com/shorts/" + id, id, false},
		{"https://www.youtube.com/embed/" + id, id, false},
		{"nope", "", true},
		{"https://example.com/watch?v=" + id, "", true},
		{"", "", false},
	}
	for _, c := range cases {
		got, err := normalizeYouTubeVideoID(c.in)
		if (err != nil) != c.wantErr {
			t.Errorf("normalizeYouTubeVideoID(%q) error = %v, wantErr %v", c.in, err, c.wantErr)
			continue
		}
		if got != c.want {
			t.Errorf("normalizeYouTubeVideoID(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseIRCLine(t *testing.T) {
	line := `@badge-info=;badges=moderator/1,subscriber/12;color=#1E90FF;display-name=Alice :alice!alice@alice.tmi.twitch.tv PRIVMSG #chan :hello world`
	tags, prefix, command, params := parseIRCLine(line)
	if command != "PRIVMSG" {
		t.Fatalf("command = %q, want PRIVMSG", command)
	}
	if prefix != "alice!alice@alice.tmi.twitch.tv" {
		t.Errorf("prefix = %q", prefix)
	}
	if tags["display-name"] != "Alice" {
		t.Errorf("display-name = %q, want Alice", tags["display-name"])
	}
	if tags["color"] != "#1E90FF" {
		t.Errorf("color = %q", tags["color"])
	}
	if len(params) != 2 || params[0] != "#chan" || params[1] != "hello world" {
		t.Errorf("params = %#v", params)
	}
}

func TestParseIRCLineEscapes(t *testing.T) {
	tags, _, command, params := parseIRCLine(`@msgid=abc :tmi.twitch.tv PING`)
	if command != "PING" {
		t.Fatalf("command = %q", command)
	}
	if tags["msgid"] != "abc" {
		t.Errorf("msgid = %q", tags["msgid"])
	}
	if len(params) != 0 {
		t.Errorf("params = %#v, want none", params)
	}

	// IRCv3 escapes a literal semicolon as "\:" so that ";" stays the tag
	// separator.
	tags, _, _, _ = parseIRCLine(`@x=a\sb\:c IGNORED`)
	if tags["x"] != "a b;c" {
		t.Errorf("escaped tag = %q, want %q", tags["x"], "a b;c")
	}
}

func TestRedactAPIKey(t *testing.T) {
	const key = "abc/def+ghi"
	errText := "Get \"https://www.googleapis.com/youtube/v3/liveChat/messages?key=" + url.QueryEscape(key) + "\": dial failed"
	got := redactAPIkey(errText, key)
	if strings.Contains(got, key) || strings.Contains(got, url.QueryEscape(key)) {
		t.Fatalf("API key was not redacted: %q", got)
	}
	if !strings.Contains(got, "[REDACTED_API_KEY]") {
		t.Fatalf("redaction marker missing: %q", got)
	}
}

func TestMarkYouTubeSeen(t *testing.T) {
	m := newChatManager(newChatHub())
	if !m.markYouTubeSeen("video", "message-1") {
		t.Fatal("first sighting should be new")
	}
	if m.markYouTubeSeen("video", "message-1") {
		t.Fatal("duplicate ID should not be new")
	}
	if !m.markYouTubeSeen("video", "") {
		t.Fatal("empty IDs should pass through")
	}
	if !m.markYouTubeSeen("other", "message-1") {
		t.Fatal("IDs are scoped per video")
	}
}

func TestParseYouTubePollSeconds(t *testing.T) {
	cases := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"", defaultYouTubePollSeconds, false},
		{"   ", defaultYouTubePollSeconds, false},
		{"1", 0, true},
		{"2", 2, false},
		{"15", 15, false},
		{"60", 60, false},
		{"0", 0, true},
		{"61", 0, true},
		{"abc", 0, true},
		{"1.5", 0, true},
	}
	for _, tc := range cases {
		got, err := parseYouTubePollSeconds(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseYouTubePollSeconds(%q) error = nil, want error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseYouTubePollSeconds(%q) error = %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseYouTubePollSeconds(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestEffectiveYouTubePollInterval(t *testing.T) {
	cases := []struct {
		name        string
		recommended int
		configured  int
		want        time.Duration
	}{
		{"configured wins over faster recommendation", 2000, 15, 15 * time.Second},
		{"recommendation wins when slower", 30000, 15, 30 * time.Second},
		{"recommendation within range", 10000, 20, 20 * time.Second},
		{"recommendation capped at 60s", 120000, 5, 60 * time.Second},
		{"minimum 2s", 500, 2, 2 * time.Second},
		{"missing recommendation falls back to configured", 0, 15, 15 * time.Second},
	}
	for _, tc := range cases {
		if got := effectiveYouTubePollInterval(tc.recommended, tc.configured); got != tc.want {
			t.Errorf("%s: effectiveYouTubePollInterval(%d, %d) = %v, want %v", tc.name, tc.recommended, tc.configured, got, tc.want)
		}
	}
}

func TestIsYouTubeQuotaError(t *testing.T) {
	quota := errors.New(`youtube liveChat API: 403 Forbidden: The request cannot be completed because you have exceeded your quota.`)
	if !isYouTubeQuotaError(quota) {
		t.Fatal("quota error was not detected")
	}
	if isYouTubeQuotaError(errors.New("youtube liveChat API: 500 Internal Server Error")) {
		t.Fatal("unrelated error was treated as quota exhaustion")
	}
	if isYouTubeQuotaError(nil) {
		t.Fatal("nil error was treated as quota exhaustion")
	}
}

func TestNextYouTubeQuotaReset(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skipf("timezone data unavailable: %v", err)
	}
	now := time.Date(2026, time.January, 10, 23, 59, 0, 0, loc)
	want := time.Date(2026, time.January, 11, 0, 0, 0, 0, loc)
	if got := nextYouTubeQuotaReset(now); !got.Equal(want) {
		t.Fatalf("nextYouTubeQuotaReset(%v) = %v, want %v", now, got, want)
	}
}

func TestChatHubHistoryAndSubscription(t *testing.T) {
	hub := newChatHub()
	ch, unsubscribe, history := hub.Subscribe()
	defer unsubscribe()
	if len(history) != 0 {
		t.Fatalf("fresh history length = %d, want 0", len(history))
	}

	hub.Publish(ChatMessage{Platform: "twitch", Author: "a", Text: "one"})
	hub.Publish(ChatMessage{Platform: "youtube", Author: "b", Text: "two"})

	for want := uint64(1); want <= 2; want++ {
		select {
		case msg := <-ch:
			if msg.Seq != want {
				t.Errorf("seq = %d, want %d", msg.Seq, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for message %d", want)
		}
	}

	_, unsubscribeHistory, history := hub.Subscribe()
	defer unsubscribeHistory()
	if len(history) != 2 {
		t.Fatalf("history length = %d, want 2", len(history))
	}
	if history[0].Seq != 1 || history[1].Seq != 2 {
		t.Errorf("history seqs = %d,%d", history[0].Seq, history[1].Seq)
	}
}

func TestChatHubTrimsHistory(t *testing.T) {
	hub := newChatHub()
	for i := 0; i < chatHistorySize+25; i++ {
		hub.Publish(ChatMessage{Platform: "twitch", Text: "x"})
	}
	_, unsubscribe, history := hub.Subscribe()
	defer unsubscribe()
	if len(history) != chatHistorySize {
		t.Fatalf("history length = %d, want %d", len(history), chatHistorySize)
	}
	if history[len(history)-1].Seq != uint64(chatHistorySize+25) {
		t.Errorf("last seq = %d", history[len(history)-1].Seq)
	}
}

func TestTemplatesRenderChatPages(t *testing.T) {
	tpl, err := loadTemplates()
	if err != nil {
		t.Fatalf("loadTemplates: %v", err)
	}

	var buf bytes.Buffer
	data := chatView{
		baseView:      baseView{NavActive: "chat"},
		TwitchChannel: "chan",
		KickChannel:   "kickchan",
		OverlayURL:    "http://example.test/chat/overlay?token=abc",
		OverlayTheme:  "default",
		Emote7TV:      true,
		EmoteBTTV:     true,
		EmoteFFZ:      false,
		TwitchStatus:  "connected",
		KickStatus:    "connected",
		YouTubeStatus: "disabled",
	}
	if err := tpl.chat.ExecuteTemplate(&buf, "base", data); err != nil {
		t.Fatalf("render chat: %v", err)
	}
	if !bytes.Contains(buf.Bytes(), []byte("Unified chat")) {
		t.Errorf("chat page missing expected heading")
	}
	if !bytes.Contains(buf.Bytes(), []byte(`id="chat-settings-toggle"`)) {
		t.Errorf("chat page missing settings toggle")
	}
	if !bytes.Contains(buf.Bytes(), []byte(`id="chat-settings-panel" hidden`)) {
		t.Errorf("chat settings panel should start hidden")
	}
	if !bytes.Contains(buf.Bytes(), []byte(`id="chat-jump" hidden`)) {
		t.Errorf("chat auto-scroll button should start hidden")
	}
	if !bytes.Contains(buf.Bytes(), []byte(`name="overlay_theme"`)) {
		t.Errorf("chat page missing overlay theme selector")
	}
	if bytes.Contains(buf.Bytes(), []byte(`name="regenerate_token"`)) {
		t.Errorf("chat page should not use a regenerate token checkbox")
	}
	if !bytes.Contains(buf.Bytes(), []byte(`id="overlay-token-regenerate"`)) {
		t.Errorf("chat page missing regenerate token button")
	}
	if !bytes.Contains(buf.Bytes(), []byte(`id="overlay-url"`)) {
		t.Errorf("chat page missing OBS browser source URL")
	}
	for _, title := range []string{"Chat sources", "YouTube", "OBS overlay", "Third-party emotes"} {
		if !bytes.Contains(buf.Bytes(), []byte(title)) {
			t.Errorf("chat page missing %q settings group", title)
		}
	}
	if !bytes.Contains(buf.Bytes(), []byte(`name="kick_channel"`)) || !bytes.Contains(buf.Bytes(), []byte(`value="kickchan"`)) {
		t.Errorf("chat page missing Kick channel setting")
	}
	if !bytes.Contains(buf.Bytes(), []byte(`data-chat-status="kick"`)) {
		t.Errorf("chat page missing Kick connection status")
	}
	if !bytes.Contains(buf.Bytes(), []byte(`value="default" selected`)) {
		t.Errorf("chat page should preselect the active overlay theme")
	}
	for _, name := range []string{"emotes_7tv", "emotes_bttv", "emotes_ffz"} {
		if !bytes.Contains(buf.Bytes(), []byte(`name="`+name+`"`)) {
			t.Errorf("chat page missing %s checkbox", name)
		}
	}
	if !bytes.Contains(buf.Bytes(), []byte(`name="emotes_7tv" value="1" checked`)) {
		t.Errorf("chat page should check the enabled 7TV emote toggle")
	}
	if bytes.Contains(buf.Bytes(), []byte(`name="emotes_ffz" value="1" checked`)) {
		t.Errorf("chat page should not check the disabled FFZ emote toggle")
	}

	buf.Reset()
	if err := tpl.chatOverlay.ExecuteTemplate(&buf, "overlay", chatOverlayView{EventsURL: "/chat/overlay/events?token=abc", Theme: "bubbles"}); err != nil {
		t.Fatalf("render overlay: %v", err)
	}
	// html/template JS-escapes the URL inside the string literal, so assert
	// on the stable pieces rather than the raw path.
	if !bytes.Contains(buf.Bytes(), []byte("EventSource")) || !bytes.Contains(buf.Bytes(), []byte("abc")) {
		t.Errorf("overlay page missing events URL wiring")
	}
	if !bytes.Contains(buf.Bytes(), []byte(`class="theme-bubbles"`)) {
		t.Errorf("overlay page missing bubbles theme class")
	}
	if !bytes.Contains(buf.Bytes(), []byte("Comic+Neue")) {
		t.Errorf("overlay page missing Comic Neue font")
	}

	buf.Reset()
	if err := tpl.chatOverlay.ExecuteTemplate(&buf, "overlay", chatOverlayView{EventsURL: "/chat/overlay/events?token=abc", Theme: "terminal"}); err != nil {
		t.Fatalf("render overlay: %v", err)
	}
	if !bytes.Contains(buf.Bytes(), []byte(`class="theme-terminal"`)) {
		t.Errorf("overlay page missing terminal theme class")
	}
	if !bytes.Contains(buf.Bytes(), []byte("JetBrains+Mono")) {
		t.Errorf("overlay page missing JetBrains Mono font")
	}
	if !bytes.Contains(buf.Bytes(), []byte("m.parts")) {
		t.Errorf("overlay page missing inline emote rendering")
	}
	if !bytes.Contains(buf.Bytes(), []byte("idleClearMs")) || !bytes.Contains(buf.Bytes(), []byte("clearIfIdle")) {
		t.Errorf("overlay page missing idle clear wiring")
	}
	if !bytes.Contains(buf.Bytes(), []byte("3 * 60 * 1000")) {
		t.Errorf("overlay idle clear should be 3 minutes")
	}
}

func TestOverlayTokenAuth(t *testing.T) {
	state := newAppState(Config{Chat: ChatConfig{OverlayToken: "secret-token"}})
	tpl, err := loadTemplates()
	if err != nil {
		t.Fatalf("loadTemplates: %v", err)
	}
	srv := newServer(state, tpl)
	defer srv.Close()

	handler := srv.Handler()

	t.Run("valid token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/chat/overlay?token=secret-token", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte("secret-token")) {
			t.Errorf("overlay body missing events URL token")
		}
	})

	t.Run("invalid token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/chat/overlay?token=wrong", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("missing token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/chat/overlay", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("chat page requires login", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/chat", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("status = %d, want 303", rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "/login" {
			t.Errorf("Location = %q, want /login", loc)
		}
	})
}

func TestChatOverlayTokenRegeneration(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)
	t.Setenv("AppData", tmp)

	state := newAppState(Config{Chat: ChatConfig{OverlayToken: "old-token"}})
	tpl, err := loadTemplates()
	if err != nil {
		t.Fatalf("loadTemplates: %v", err)
	}
	srv := newServer(state, tpl)
	defer srv.Close()

	req := httptest.NewRequest(http.MethodPost, "http://example.com/chat/overlay/token", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: srv.createSession()})
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	var body struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	token := state.ChatSettings().OverlayToken
	if token == "" || token == "old-token" {
		t.Fatalf("token was not regenerated: %q", token)
	}
	if want := "token=" + url.QueryEscape(token); !strings.Contains(body.URL, want) {
		t.Errorf("response URL = %q, want it to contain %q", body.URL, want)
	}

	saved, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if saved.Chat.OverlayToken != token {
		t.Errorf("saved token = %q, want %q", saved.Chat.OverlayToken, token)
	}
}

func TestIsTransientChatError(t *testing.T) {
	timeout := timeoutNetError{}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"idle timeout", timeout, true},
		{"eof", io.EOF, true},
		{"wrapped eof", fmt.Errorf("kick closed the connection: %w", io.EOF), true},
		{"closed socket", net.ErrClosed, true},
		{"normal close", &websocket.CloseError{Code: websocket.CloseNormalClosure}, true},
		{"abnormal close", &websocket.CloseError{Code: websocket.CloseAbnormalClosure}, true},
		{"pusher error", errors.New("kick Pusher error: invalid auth"), false},
		{"http error", errors.New("kick channel API: 404 Not Found"), false},
	}
	for _, c := range cases {
		if got := isTransientChatError(c.err); got != c.want {
			t.Errorf("%s: isTransientChatError(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "read tcp: i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }
