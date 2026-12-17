package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	kickChannelAPI  = "https://kick.com/api/v2/channels/"
	kickRealtimeAPI = "https://web.kick.com/api/v1/realtime/channels/"
	kickEmoteBase   = "https://files.kick.com/emotes/"
	kickUserAgent   = "Mozilla/5.0 (X11; Linux x86_64; rv:162.0) Gecko/20100101 Firefox/162.0"

	// Kick's Pusher connection can be silent for long stretches. Client-side
	// pings keep it alive and surface a dead peer before the read deadline.
	kickPingPeriod = 30 * time.Second
	kickWriteWait  = 10 * time.Second
	kickReadWait   = 3 * time.Minute
)

var (
	kickChannelRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	kickEmoteRE   = regexp.MustCompile(`\[emote:(\d+):([A-Za-z0-9_\-!]+)\]`)
)

type ChatroomStruct struct {
	ID int64 `json:"id"`
}

type kickChannelResponse struct {
	Chatroom ChatroomStruct `json:"chatroom"`
}

type kickRealtimeCredentials struct {
	AppKey  string `json:"app_key"`
	Cluster string `json:"cluster"`
}

type kickBadge struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type IdentityStruct struct {
	Color    string      `json:"color"`
	Badges   []kickBadge `json:"badges"`
	BadgesV2 []kickBadge `json:"badges_v2"`
}

type SenderStruct struct {
	Username string         `json:"username"`
	Slug     string         `json:"slug"`
	Identity IdentityStruct `json:"identity"`
}

type kickChatMessage struct {
	ID        string       `json:"id"`
	Content   string       `json:"content"`
	CreatedAt string       `json:"created_at"`
	Sender    SenderStruct `json:"sender"`
}

// accepts "name", "@name", "kick.com/name" or a full Kick URL
// returns the lowercase channel slug
func normalizeKickChannel(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "www.")
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "kick.com/") {
		s = s[len("kick.com/"):]
	}
	s = strings.TrimPrefix(s, "@")
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if !kickChannelRE.MatchString(s) {
		return ""
	}
	return s
}

func fetchKickChannel(ctx context.Context, client *http.Client, channel string) (kickChannelResponse, error) {
	var out kickChannelResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, kickChannelAPI+url.PathEscape(channel), nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("User-Agent", kickUserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return out, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("kick channel API: %s: %s", resp.Status, kickErrorSnippet(body))
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("decode kick channel response: %w", err)
	}
	if out.Chatroom.ID == 0 {
		return out, errors.New("kick channel has no chatroom")
	}
	return out, nil
}

func fetchKickRealtime(ctx context.Context, client *http.Client, chatroomID int64) (kickRealtimeCredentials, error) {
	body, err := json.Marshal(map[string]any{
		"client": map[string]string{
			"id":   "ffmultistream-" + randomHex(12),
			"type": "web",
		},
		"capabilities": map[string]any{
			"accepted_providers": []map[string]string{{"provider": "pusher"}},
		},
	})
	if err != nil {
		return kickRealtimeCredentials{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s%d/chat/connection", kickRealtimeAPI, chatroomID), bytes.NewReader(body))
	if err != nil {
		return kickRealtimeCredentials{}, err
	}
	req.Header.Set("User-Agent", kickUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Referer", "https://kick.com")
	req.Header.Set("x-app-platform", "web")
	resp, err := client.Do(req)
	if err != nil {
		return kickRealtimeCredentials{}, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return kickRealtimeCredentials{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return kickRealtimeCredentials{}, fmt.Errorf("kick realtime API: %s: %s", resp.Status, kickErrorSnippet(respBody))
	}

	var out struct {
		Data struct {
			Connections []struct {
				Provider    string                  `json:"provider"`
				Credentials kickRealtimeCredentials `json:"credentials"`
			} `json:"connections"`
		} `json:"data"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil {
		return kickRealtimeCredentials{}, fmt.Errorf("decode kick realtime response: %w", err)
	}
	for _, conn := range out.Data.Connections {
		if conn.Provider == "pusher" && conn.Credentials.AppKey != "" && conn.Credentials.Cluster != "" {
			return conn.Credentials, nil
		}
	}
	return kickRealtimeCredentials{}, errors.New("kick realtime API returned no Pusher connection")
}

func kickErrorSnippet(body []byte) string {
	var parsed struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Message != "" {
		return parsed.Message
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200]
	}
	if s == "" {
		return "empty response"
	}
	return s
}

func kickPusherURL(creds kickRealtimeCredentials) string {
	u := url.URL{
		Scheme:   "wss",
		Host:     "ws-" + creds.Cluster + ".pusher.com",
		Path:     "/app/" + creds.AppKey,
		RawQuery: "protocol=7&client=js&version=8.4.0&flash=false",
	}
	return u.String()
}

func (m *chatManager) runKick(ctx context.Context, channel string) {
	backoff := 2 * time.Second
	client := &http.Client{Timeout: 15 * time.Second}
	for ctx.Err() == nil {
		connected, err := m.kickSession(ctx, client, channel)
		if ctx.Err() != nil {
			return
		}
		if connected {
			backoff = 2 * time.Second
		}
		if err != nil {
			log.Printf("chat: kick %q: %v", channel, err)
			if isTransientChatError(err) {
				// An idle timeout or dropped socket is normal for a long-lived
				// websocket; reconnect quietly instead of showing a hard error.
				m.setStatus("kick", "reconnecting…")
			} else {
				m.setStatus("kick", "error: "+err.Error())
			}
		} else {
			m.setStatus("kick", "disconnected, retrying…")
		}
		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff *= 2
		if backoff > 60*time.Second {
			backoff = 60 * time.Second
		}
	}
}

// isTransientChatError reports whether err is an expected network hiccup
// (idle timeout, closed socket, aborted connection) rather than a real
// configuration or protocol failure.
func isTransientChatError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return websocket.IsCloseError(err,
		websocket.CloseNormalClosure,
		websocket.CloseGoingAway,
		websocket.CloseAbnormalClosure,
		websocket.CloseNoStatusReceived,
	)
}

func (m *chatManager) kickSession(ctx context.Context, client *http.Client, channel string) (bool, error) {
	info, err := fetchKickChannel(ctx, client, channel)
	if err != nil {
		return false, err
	}
	creds, err := fetchKickRealtime(ctx, client, info.Chatroom.ID)
	if err != nil {
		return false, err
	}

	dialer := websocket.Dialer{
		HandshakeTimeout: 15 * time.Second,
		Proxy:            http.ProxyFromEnvironment,
	}
	conn, resp, err := dialer.DialContext(ctx, kickPusherURL(creds), http.Header{
		"User-Agent": []string{kickUserAgent},
	})
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		return false, err
	}
	defer conn.Close()

	sessionDone := make(chan struct{})
	defer close(sessionDone)
	go func() {
		t := time.NewTicker(kickPingPeriod)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-sessionDone:
				return
			case <-t.C:
				// WriteControl is safe to call alongside the read loop's
				// writes, unlike WriteJSON.
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(kickWriteWait)); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	conn.SetReadLimit(1 << 20)
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(kickReadWait))
	})
	connected := false
	for {
		_ = conn.SetReadDeadline(time.Now().Add(kickReadWait))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return connected, nil
			}
			if errors.Is(err, io.EOF) {
				return connected, fmt.Errorf("kick closed the connection: %w", io.EOF)
			}
			return connected, err
		}

		var event struct {
			Event string          `json:"event"`
			Data  json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			continue
		}

		switch event.Event {
		case "pusher:connection_established":
			payload := map[string]any{
				"event": "pusher:subscribe",
				"data": map[string]any{
					"auth":    "",
					"channel": fmt.Sprintf("chatrooms.%d.v2", info.Chatroom.ID),
				},
			}
			if err := conn.WriteJSON(payload); err != nil {
				return connected, err
			}
		case "pusher_internal:subscription_succeeded":
			connected = true
			m.setStatus("kick", "connected")
		case "pusher:ping":
			if err := conn.WriteJSON(map[string]any{"event": "pusher:pong", "data": map[string]any{}}); err != nil {
				return connected, err
			}
		case "pusher:pong":
			// Keepalive response; the read deadline was refreshed by the loop.
		case "pusher:error":
			body, _ := decodePusherData(event.Data)
			return connected, fmt.Errorf("kick Pusher error: %s", kickErrorSnippet(body))
		case "App\\Events\\ChatMessageEvent":
			body, err := decodePusherData(event.Data)
			if err != nil {
				continue
			}
			if msg, ok := parseKickMessage(body, m.hub.emotes); ok {
				m.hub.Publish(msg)
			}
		}
	}
}

func decodePusherData(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty Pusher data")
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []byte(s), nil
	}
	return raw, nil
}

func parseKickMessage(raw []byte, emotes *emoteStore) (ChatMessage, bool) {
	var in kickChatMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return ChatMessage{}, false
	}
	if strings.TrimSpace(in.Content) == "" {
		return ChatMessage{}, false
	}

	author := strings.TrimSpace(in.Sender.Username)
	if author == "" {
		author = strings.TrimSpace(in.Sender.Slug)
	}
	if author == "" {
		author = "Kick user"
	}

	color := in.Sender.Identity.Color
	if !validHexColor(color) {
		color = ""
	}

	t, err := time.Parse(time.RFC3339, in.CreatedAt)
	if err != nil {
		t = time.Now()
	}

	badges := append(append([]kickBadge(nil), in.Sender.Identity.Badges...), in.Sender.Identity.BadgesV2...)
	return ChatMessage{
		ID:       in.ID,
		Platform: "kick",
		Author:   author,
		Text:     in.Content,
		Parts:    kickMessageParts(in.Content, emotes),
		Color:    color,
		Time:     t.UTC().Format(time.RFC3339),
		Mod:      kickHasBadge(badges, "moderator", "broadcaster", "owner"),
		Sub:      kickHasBadge(badges, "subscriber", "founder"),
	}, true
}

func kickHasBadge(badges []kickBadge, names ...string) bool {
	for _, badge := range badges {
		for _, name := range names {
			if strings.EqualFold(badge.Type, name) || strings.EqualFold(badge.Name, name) {
				return true
			}
		}
	}
	return false
}

// kickMessageParts converts Kick's [emote:id:name] tokens to image parts and
// runs the remaining text through the shared third-party emote tokenizer.
func kickMessageParts(text string, emotes *emoteStore) []ChatPart {
	matches := kickEmoteRE.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}

	var parts []ChatPart
	last := 0
	for _, match := range matches {
		parts = appendKickText(parts, text[last:match[0]], emotes)
		id := text[match[2]:match[3]]
		name := text[match[4]:match[5]]
		parts = append(parts, ChatPart{
			Type: "emote",
			URL:  kickEmoteBase + id + "/fullsize",
			Name: name,
		})
		last = match[1]
	}
	parts = appendKickText(parts, text[last:], emotes)
	return parts
}

func appendKickText(parts []ChatPart, text string, emotes *emoteStore) []ChatPart {
	if text == "" {
		return parts
	}
	if emotes != nil {
		if tokenized := emotes.tokenize(text); len(tokenized) > 0 {
			return append(parts, tokenized...)
		}
	}
	return append(parts, ChatPart{Type: "text", Text: text})
}
