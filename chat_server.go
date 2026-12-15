package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type chatView struct {
	baseView
	TwitchChannel       string
	KickChannel         string
	YouTubeVideoID      string
	HasYouTubeAPIKey    bool
	YouTubePollInterval string
	OverlayURL          string
	OverlayTheme        string
	Emote7TV            bool
	EmoteBTTV           bool
	EmoteFFZ            bool
	TwitchStatus        string
	KickStatus          string
	YouTubeStatus       string
}

type chatOverlayView struct {
	EventsURL string
	Theme     string
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	// The page contains the overlay token, so keep it out of shared caches.
	w.Header().Set("Cache-Control", "no-store")

	cfg := s.state.ChatSettings()
	status := s.chat.Status()

	pollInterval := cfg.YouTubePollInterval
	if pollInterval == "" {
		pollInterval = strconv.Itoa(defaultYouTubePollSeconds)
	}

	base := s.snapshot(r)
	base.NavActive = "chat"
	s.render(w, s.tpl.chat, chatView{
		baseView:            base,
		TwitchChannel:       cfg.TwitchChannel,
		KickChannel:         cfg.KickChannel,
		YouTubeVideoID:      cfg.YouTubeVideoID,
		HasYouTubeAPIKey:    cfg.YouTubeAPIKey != "",
		YouTubePollInterval: pollInterval,
		OverlayURL:          overlayURL(r, cfg.OverlayToken),
		OverlayTheme:        normalizeOverlayTheme(cfg.OverlayTheme),
		Emote7TV:            cfg.Emote7TVEnabled(),
		EmoteBTTV:           cfg.EmoteBTTVEnabled(),
		EmoteFFZ:            cfg.EmoteFFZEnabled(),
		TwitchStatus:        statusOr(status, "twitch"),
		KickStatus:          statusOr(status, "kick"),
		YouTubeStatus:       statusOr(status, "youtube"),
	})
}

func (s *Server) handleChatSettings(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		redirectFlash(w, r, "/chat", "err", "invalid_chat")
		return
	}

	current := s.state.ChatSettings()
	cfg := current

	twitchRaw := strings.TrimSpace(r.PostFormValue("twitch_channel"))
	if twitchRaw == "" {
		cfg.TwitchChannel = ""
	} else {
		channel := normalizeTwitchChannel(twitchRaw)
		if channel == "" {
			redirectFlash(w, r, "/chat", "err", "invalid_twitch")
			return
		}
		cfg.TwitchChannel = channel
	}

	kickRaw := strings.TrimSpace(r.PostFormValue("kick_channel"))
	if kickRaw == "" {
		cfg.KickChannel = ""
	} else {
		channel := normalizeKickChannel(kickRaw)
		if channel == "" {
			redirectFlash(w, r, "/chat", "err", "invalid_kick")
			return
		}
		cfg.KickChannel = channel
	}

	videoRaw := strings.TrimSpace(r.PostFormValue("youtube_video"))
	if videoRaw == "" {
		cfg.YouTubeVideoID = ""
	} else {
		videoID, err := normalizeYouTubeVideoID(videoRaw)
		if err != nil {
			redirectFlash(w, r, "/chat", "err", "invalid_youtube")
			return
		}
		cfg.YouTubeVideoID = videoID
	}

	pollSeconds, err := parseYouTubePollSeconds(r.PostFormValue("youtube_poll_interval"))
	if err != nil {
		redirectFlash(w, r, "/chat", "err", "invalid_youtube_poll")
		return
	}
	cfg.YouTubePollInterval = strconv.Itoa(pollSeconds)

	if r.PostFormValue("clear_api_key") != "" {
		cfg.YouTubeAPIKey = ""
	} else if key := strings.TrimSpace(r.PostFormValue("youtube_api_key")); key != "" {
		cfg.YouTubeAPIKey = key
	}
	if cfg.YouTubeVideoID != "" && cfg.YouTubeAPIKey == "" {
		redirectFlash(w, r, "/chat", "err", "missing_api_key")
		return
	}

	themeRaw := r.PostFormValue("overlay_theme")
	if !validOverlayTheme(themeRaw) {
		redirectFlash(w, r, "/chat", "err", "invalid_theme")
		return
	}
	cfg.OverlayTheme = normalizeOverlayTheme(themeRaw)

	cfg.Emotes = &EmoteConfig{
		SevenTV: r.PostFormValue("emotes_7tv") != "",
		BTTV:    r.PostFormValue("emotes_bttv") != "",
		FFZ:     r.PostFormValue("emotes_ffz") != "",
	}

	if cfg.OverlayToken == "" {
		cfg.OverlayToken = randomHex(24)
	}

	// Persist first. If the write fails, leave both the in-memory settings and
	// the running connectors untouched so they cannot drift from config.toml.
	toSave := s.state.configForSave()
	toSave.Chat = cfg
	if err := SaveConfig(toSave); err != nil {
		log.Printf("SaveConfig failed: %v", err)
		redirectFlash(w, r, "/chat", "err", "save_failed")
		return
	}

	s.state.UpdateChatSettings(cfg)
	// Theme and token changes only affect the overlay page; emote toggles just
	// reload the emote maps. Only a source change needs to restart the
	// connectors.
	sourceChanged := cfg.TwitchChannel != current.TwitchChannel ||
		cfg.KickChannel != current.KickChannel ||
		cfg.YouTubeVideoID != current.YouTubeVideoID ||
		cfg.YouTubeAPIKey != current.YouTubeAPIKey ||
		cfg.YouTubePollInterval != current.YouTubePollInterval
	emoteChanged := cfg.Emote7TVEnabled() != current.Emote7TVEnabled() ||
		cfg.EmoteBTTVEnabled() != current.EmoteBTTVEnabled() ||
		cfg.EmoteFFZEnabled() != current.EmoteFFZEnabled()
	switch {
	case sourceChanged:
		s.chat.Restart(cfg)
	case emoteChanged:
		s.chat.RefreshEmotes(cfg)
	}
	redirectFlash(w, r, "/chat", "msg", "chat_saved")
}

// handleChatOverlayToken rotates the overlay token immediately. The chat
// settings form only needs to submit the token on first use, so the button
// next to the OBS browser source URL can call this without saving the form.
func (s *Server) handleChatOverlayToken(w http.ResponseWriter, r *http.Request) {
	cfg := s.state.ChatSettings()
	cfg.OverlayToken = randomHex(24)

	toSave := s.state.configForSave()
	toSave.Chat = cfg
	if err := SaveConfig(toSave); err != nil {
		log.Printf("SaveConfig failed: %v", err)
		if wantsJSON(r) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"save_failed"}`)
			return
		}
		redirectFlash(w, r, "/chat", "err", "save_failed")
		return
	}

	s.state.UpdateChatSettings(cfg)

	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(struct {
			URL string `json:"url"`
		}{URL: overlayURL(r, cfg.OverlayToken)})
		return
	}
	redirectFlash(w, r, "/chat", "msg", "chat_token_regenerated")
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

func (s *Server) handleChatStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(s.chat.Status())
}

func (s *Server) handleChatOverlay(w http.ResponseWriter, r *http.Request) {
	cfg := s.state.ChatSettings()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	data := chatOverlayView{
		EventsURL: "/chat/overlay/events?token=" + url.QueryEscape(cfg.OverlayToken),
		Theme:     normalizeOverlayTheme(cfg.OverlayTheme),
	}
	if err := s.tpl.chatOverlay.ExecuteTemplate(w, "overlay", data); err != nil {
		log.Printf("template render error (chat overlay): %v", err)
	}
}

func (s *Server) handleChatEvents(w http.ResponseWriter, r *http.Request) {
	s.serveChatEvents(w, r, true)
}

func (s *Server) handleChatOverlayEvents(w http.ResponseWriter, r *http.Request) {
	s.serveChatEvents(w, r, false)
}

// serveChatEvents streams messages over SSE. withHistory is true for the
// authenticated chat page and false for the public OBS overlay.
func (s *Server) serveChatEvents(w http.ResponseWriter, r *http.Request, withHistory bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")

	messages, unsubscribe, history := s.hub.Subscribe()
	defer unsubscribe()

	if !writeSSE(w, "epoch", s.hub.Epoch()) {
		return
	}

	var lastSeq uint64
	if withHistory {
		if len(history) > 0 {
			lastSeq = history[len(history)-1].Seq
		} else {
			history = []ChatMessage{}
		}
		if !writeSSE(w, "history", history) {
			return
		}
	}
	flusher.Flush()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdown:
			return
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case msg, ok := <-messages:
			if !ok {
				return
			}
			if msg.Seq <= lastSeq {
				continue
			}
			lastSeq = msg.Seq
			if !writeSSE(w, "message", msg) {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSE(w io.Writer, event string, data any) bool {
	payload, err := json.Marshal(data)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, payload); err != nil {
		return false
	}
	return true
}

func (s *Server) validOverlayToken(r *http.Request) bool {
	expected := s.state.ChatSettings().OverlayToken
	actual := r.URL.Query().Get("token")
	if expected == "" || actual == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}

func isOverlayPath(path string) bool {
	return path == "/chat/overlay" || path == "/chat/overlay/events"
}

var overlayThemes = map[string]struct{}{
	"default":  {},
	"bubbles":  {},
	"terminal": {},
}

// normalizeOverlayTheme maps unknown or empty values to the default theme.
func normalizeOverlayTheme(raw string) string {
	theme := strings.ToLower(strings.TrimSpace(raw))
	if _, ok := overlayThemes[theme]; ok {
		return theme
	}
	return "default"
}

// validOverlayTheme reports whether raw is an allowed theme. An empty value is
// accepted and treated as the default for older forms or configs.
func validOverlayTheme(raw string) bool {
	theme := strings.ToLower(strings.TrimSpace(raw))
	if theme == "" {
		return true
	}
	_, ok := overlayThemes[theme]
	return ok
}

func statusOr(status map[string]string, key string) string {
	if v := status[key]; v != "" {
		return v
	}
	return "disabled"
}

func overlayURL(r *http.Request, token string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/chat/overlay?token=" + url.QueryEscape(token)
}
