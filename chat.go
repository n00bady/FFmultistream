package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	chatHistorySize = 200
	chatSubBuffer   = 64
	twitchIRCHost   = "irc.chat.twitch.tv:6697"
	youtubeAPIBase  = "https://www.googleapis.com/youtube/v3"

	defaultYouTubePollSeconds = 15
	minYouTubePollSeconds     = 2
	maxYouTubePollSeconds     = 60
	minYouTubePollDuration    = 2 * time.Second
	maxYouTubePollDuration    = 60 * time.Second
)

// ChatPart is a run of message text or an inline emote image. Messages are
// split on the server so both the authenticated chat page and the public OBS
// overlay render emotes without downloading an emote map.
type ChatPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	URL  string `json:"url,omitempty"`
	Name string `json:"name,omitempty"`
}

// ChatMessage is one rendered chat line. Seq is assigned by the hub and is
// used by the browser to drop duplicates when a history snapshot overlaps the
// live stream.
type ChatMessage struct {
	Seq uint64 `json:"seq"`
	// ID is a platform message ID used for server-side de-duplication. It is
	// intentionally not sent to browsers.
	ID       string     `json:"-"`
	Platform string     `json:"platform"`
	Author   string     `json:"author"`
	Text     string     `json:"text"`
	Parts    []ChatPart `json:"parts,omitempty"`
	Color    string     `json:"color,omitempty"`
	Time     string     `json:"time"`
	Mod      bool       `json:"mod,omitempty"`
	Sub      bool       `json:"sub,omitempty"`
	History  bool       `json:"history,omitempty"`
}

// chatHub fans messages out to connected SSE clients and keeps a short
// history so a freshly opened page has something to show.
type chatHub struct {
	mu     sync.Mutex
	epoch  string
	seq    uint64
	recent []ChatMessage
	subs   map[chan ChatMessage]struct{}
	emotes *emoteStore
}

func newChatHub() *chatHub {
	return &chatHub{
		// Sequence numbers restart from zero with the process. Browsers use
		// this epoch to discard their old sequence baseline after a restart.
		epoch:  randomHex(8),
		recent: make([]ChatMessage, 0, chatHistorySize),
		subs:   make(map[chan ChatMessage]struct{}),
		emotes: newEmoteStore(),
	}
}

// Epoch identifies this hub instance. It never changes for the lifetime of
// the process.
func (h *chatHub) Epoch() string {
	return h.epoch
}

// Publish assigns a sequence number, stores the message in history and sends
// it to subscribers. A slow subscriber is skipped rather than blocking the
// chat connectors.
func (h *chatHub) Publish(msg ChatMessage) {
	if msg.Parts == nil {
		msg.Parts = h.emotes.tokenize(msg.Text)
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	h.seq++
	msg.Seq = h.seq
	h.recent = append(h.recent, msg)
	if len(h.recent) > chatHistorySize {
		h.recent = append([]ChatMessage(nil), h.recent[len(h.recent)-chatHistorySize:]...)
	}
	for ch := range h.subs {
		select {
		case ch <- msg:
		default:
		}
	}
}

// Subscribe registers a live message channel and returns the current history.
// Messages published between Subscribe returning and the caller rendering the
// history can appear in both; consumers dedupe with Seq.
func (h *chatHub) Subscribe() (<-chan ChatMessage, func(), []ChatMessage) {
	h.mu.Lock()
	ch := make(chan ChatMessage, chatSubBuffer)
	h.subs[ch] = struct{}{}
	history := append([]ChatMessage(nil), h.recent...)
	h.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			close(ch)
			h.mu.Unlock()
		})
	}
	return ch, unsubscribe, history
}

// chatManager owns the connector goroutines. Restart is used whenever the
// settings page changes the configuration.
type chatManager struct {
	hub *chatHub

	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	ctx         context.Context
	wg          sync.WaitGroup

	mu     sync.Mutex
	status map[string]string

	seenMu         sync.Mutex
	youtubeSeen    map[string]map[string]struct{}
	youtubeChatIDs map[string]string
}

func newChatManager(hub *chatHub) *chatManager {
	return &chatManager{
		hub:            hub,
		status:         map[string]string{"twitch": "disabled", "kick": "disabled", "youtube": "disabled"},
		youtubeSeen:    make(map[string]map[string]struct{}),
		youtubeChatIDs: make(map[string]string),
	}
}

// markYouTubeSeen records a live chat message ID and reports whether it is new.
// The seen set survives connector restarts so a reconnect does not republish
// the backlog with fresh sequence numbers.
func (m *chatManager) markYouTubeSeen(videoID, id string) bool {
	if id == "" {
		return true
	}
	m.seenMu.Lock()
	defer m.seenMu.Unlock()

	seen := m.youtubeSeen[videoID]
	if seen == nil {
		seen = make(map[string]struct{})
		m.youtubeSeen[videoID] = seen
	}
	if _, ok := seen[id]; ok {
		return false
	}
	// Keep a bound on memory for very long streams. Losing an ID only risks
	// re-publishing that old message; it never causes a new message to be
	// dropped.
	if len(seen) >= 10000 {
		n := 0
		for old := range seen {
			if n%2 == 0 {
				delete(seen, old)
			}
			n++
		}
	}
	seen[id] = struct{}{}
	return true
}

func (m *chatManager) youtubeSeenCount(videoID string) int {
	m.seenMu.Lock()
	defer m.seenMu.Unlock()
	return len(m.youtubeSeen[videoID])
}

func (m *chatManager) youtubeChatID(videoID string) string {
	m.seenMu.Lock()
	defer m.seenMu.Unlock()
	return m.youtubeChatIDs[videoID]
}

func (m *chatManager) setYouTubeChatID(videoID, chatID string) {
	if videoID == "" || chatID == "" {
		return
	}
	m.seenMu.Lock()
	m.youtubeChatIDs[videoID] = chatID
	m.seenMu.Unlock()
}

func (m *chatManager) clearYouTubeChatID(videoID string) {
	m.seenMu.Lock()
	delete(m.youtubeChatIDs, videoID)
	m.seenMu.Unlock()
}

func (m *chatManager) setStatus(platform, text string) {
	m.mu.Lock()
	if m.status == nil {
		m.status = make(map[string]string)
	}
	m.status[platform] = text
	m.mu.Unlock()
}

func (m *chatManager) Status() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.status))
	maps.Copy(out, m.status)
	return out
}

// Restart stops the current connectors, waits for them to exit, and starts
// new ones for cfg.
func (m *chatManager) Restart(cfg ChatConfig) {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()

	m.stopLocked()
	m.wg.Wait()
	m.startLocked(cfg)
}

// Stop cancels every connector and waits for them to finish.
func (m *chatManager) Stop() {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()

	m.stopLocked()
	m.wg.Wait()
}

func (m *chatManager) stopLocked() {
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	m.ctx = nil
}

func (m *chatManager) startLocked(cfg ChatConfig) {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.ctx = ctx

	m.mu.Lock()
	m.status = map[string]string{"twitch": "disabled", "kick": "disabled", "youtube": "disabled"}
	m.mu.Unlock()

	gen := m.startEmotesLocked(ctx, cfg, true)

	if raw := strings.TrimSpace(cfg.TwitchChannel); raw != "" {
		if channel := normalizeTwitchChannel(raw); channel == "" {
			m.setStatus("twitch", "invalid channel")
		} else {
			m.setStatus("twitch", "connecting…")
			m.wg.Add(1)
			go func() {
				defer m.wg.Done()
				m.runTwitch(ctx, channel, gen)
			}()
		}
	}

	if raw := strings.TrimSpace(cfg.KickChannel); raw != "" {
		if channel := normalizeKickChannel(raw); channel == "" {
			m.setStatus("kick", "invalid channel")
		} else {
			m.setStatus("kick", "connecting…")
			m.wg.Add(1)
			go func() {
				defer m.wg.Done()
				m.runKick(ctx, channel)
			}()
		}
	}

	rawVideo := strings.TrimSpace(cfg.YouTubeVideoID)
	apiKey := strings.TrimSpace(cfg.YouTubeAPIKey)
	pollSeconds, err := parseYouTubePollSeconds(cfg.YouTubePollInterval)
	if err != nil {
		log.Printf("chat: youtube poll interval %q: %v; using %ds", cfg.YouTubePollInterval, err, defaultYouTubePollSeconds)
		pollSeconds = defaultYouTubePollSeconds
	}
	if rawVideo != "" {
		videoID, err := normalizeYouTubeVideoID(rawVideo)
		switch {
		case err != nil:
			m.setStatus("youtube", "invalid video")
		case apiKey == "":
			m.setStatus("youtube", "needs API key")
		case videoID != "":
			m.setStatus("youtube", "connecting…")
			m.wg.Add(1)
			go func() {
				defer m.wg.Done()
				m.runYouTube(ctx, videoID, apiKey, pollSeconds)
			}()
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ---------------------------------------------------------------------------
// Twitch IRC (anonymous read-only)
// ---------------------------------------------------------------------------

func (m *chatManager) runTwitch(ctx context.Context, channel string, gen uint64) {
	backoff := time.Second
	for ctx.Err() == nil {
		connected, err := m.twitchSession(ctx, channel, gen)
		if ctx.Err() != nil {
			return
		}
		if connected {
			backoff = time.Second
		}
		if err != nil {
			log.Printf("chat: twitch %q: %v", channel, err)
			m.setStatus("twitch", "error: "+err.Error())
		} else {
			m.setStatus("twitch", "disconnected, retrying…")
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

func (m *chatManager) twitchSession(ctx context.Context, channel string, gen uint64) (bool, error) {
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second},
		Config:    &tls.Config{ServerName: "irc.chat.twitch.tv"},
	}
	// DialContext lets Stop/Restart and shutdown interrupt a pending dial
	// instead of blocking for the full dial timeout.
	conn, err := dialer.DialContext(ctx, "tcp", twitchIRCHost)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	// Closing the socket unblocks the reader when the manager cancels us.
	sessionDone := make(chan struct{})
	defer close(sessionDone)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-sessionDone:
		}
	}()

	nick := "justinfan" + strconv.FormatInt(time.Now().UnixNano()%100000, 10)
	if _, err := fmt.Fprintf(conn, "CAP REQ :twitch.tv/tags\r\nNICK %s\r\nJOIN #%s\r\n", nick, channel); err != nil {
		return false, err
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	connected := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if ctx.Err() != nil {
				return connected, nil
			}
			if errors.Is(err, io.EOF) {
				return connected, errors.New("twitch closed the connection")
			}
			return connected, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}

		tags, prefix, command, params := parseIRCLine(line)
		switch command {
		case "PING":
			payload := strings.Join(params, " ")
			if payload == "" {
				payload = "tmi.twitch.tv"
			}
			_ = writeIRC(conn, "PONG :"+payload)
		case "366": // end of NAMES: the channel join completed
			connected = true
			m.setStatus("twitch", "connected")
		case "ROOMSTATE":
			// The channel's numeric Twitch ID is needed by the 7TV and BTTV
			// APIs. ROOMSTATE carries it once we have joined.
			m.noteTwitchChannelID(ctx, gen, tags)
		case "RECONNECT":
			return connected, errors.New("twitch requested a reconnect")
		case "NOTICE":
			text := ""
			if len(params) > 0 {
				text = params[len(params)-1]
			}
			lower := strings.ToLower(text)
			if strings.Contains(lower, "login authentication failed") || strings.Contains(lower, "improperly formatted auth") {
				return connected, errors.New(text)
			}
		case "PRIVMSG":
			if len(params) < 2 {
				continue
			}
			// Twitch does not always send ROOMSTATE to anonymous readers, but
			// every PRIVMSG carries the same room-id tag.
			m.noteTwitchChannelID(ctx, gen, tags)
			author := tags["display-name"]
			if author == "" {
				author = ircNick(prefix)
			}
			if author == "" {
				author = "Twitch user"
			}
			color := tags["color"]
			if !validHexColor(color) {
				color = ""
			}
			badges := tags["badges"]
			m.hub.Publish(ChatMessage{
				Platform: "twitch",
				Author:   author,
				Text:     params[1],
				Color:    color,
				Time:     time.Now().UTC().Format(time.RFC3339),
				Mod:      strings.Contains(badges, "moderator/") || strings.Contains(badges, "broadcaster/"),
				Sub:      strings.Contains(badges, "subscriber/") || strings.Contains(badges, "founder/"),
			})
		}
	}
}

func writeIRC(conn net.Conn, line string) error {
	_, err := io.WriteString(conn, line+"\r\n")
	return err
}

func ircNick(prefix string) string {
	if before, _, found := strings.Cut(prefix, "!"); found {
		return before
	}
	return prefix
}

// parseIRCLine splits an IRC line into tags, prefix, command and params.
func parseIRCLine(line string) (tags map[string]string, prefix, command string, params []string) {
	line = strings.TrimRight(line, "\r\n")

	if strings.HasPrefix(line, "@") {
		end := strings.IndexByte(line, ' ')
		if end < 0 {
			return nil, "", "", nil
		}
		tags = make(map[string]string)
		for pair := range strings.SplitSeq(line[1:end], ";") {
			if pair == "" {
				continue
			}
			k, v, _ := strings.Cut(pair, "=")
			tags[k] = unescapeIRCTag(v)
		}
		line = strings.TrimLeft(line[end+1:], " ")
	}

	if strings.HasPrefix(line, ":") {
		end := strings.IndexByte(line, ' ')
		if end < 0 {
			return tags, line[1:], "", nil
		}
		prefix = line[1:end]
		line = line[end+1:]
	}

	if idx := strings.IndexByte(line, ' '); idx >= 0 {
		command = line[:idx]
		line = strings.TrimLeft(line[idx+1:], " ")
	} else {
		return tags, prefix, line, nil
	}

	for line != "" {
		if strings.HasPrefix(line, ":") {
			params = append(params, line[1:])
			break
		}
		idx := strings.IndexByte(line, ' ')
		if idx < 0 {
			params = append(params, line)
			break
		}
		params = append(params, line[:idx])
		line = strings.TrimLeft(line[idx+1:], " ")
	}
	return tags, prefix, command, params
}

func unescapeIRCTag(v string) string {
	if !strings.ContainsRune(v, '\\') {
		return v
	}
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] != '\\' || i+1 >= len(v) {
			b.WriteByte(v[i])
			continue
		}
		i++
		switch v[i] {
		case 's':
			b.WriteByte(' ')
		case ':':
			b.WriteByte(';')
		case '\\':
			b.WriteByte('\\')
		case 'r':
			b.WriteByte('\r')
		case 'n':
			b.WriteByte('\n')
		default:
			b.WriteByte(v[i])
		}
	}
	return b.String()
}

var (
	twitchChannelRE  = regexp.MustCompile(`^[a-z0-9_]{1,25}$`)
	youtubeVideoIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
)

// normalizeTwitchChannel accepts "name", "#name", "twitch.tv/name" or a full
// Twitch URL and returns the lowercase channel name.
func normalizeTwitchChannel(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "www.")
	if strings.HasPrefix(strings.ToLower(s), "twitch.tv/") {
		s = s[len("twitch.tv/"):]
	}
	// Strip a leading "#" before treating "#" as a URL fragment.
	s = strings.TrimPrefix(s, "#")
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if !twitchChannelRE.MatchString(s) {
		return ""
	}
	return s
}

// normalizeYouTubeVideoID accepts a bare 11-character video ID or common
// YouTube URLs (watch, live, shorts, youtu.be, embed).
func normalizeYouTubeVideoID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if youtubeVideoIDRE.MatchString(s) {
		return s, nil
	}

	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		u, err = url.Parse("https://" + s)
	}
	if err != nil || u.Host == "" {
		return "", errors.New("invalid YouTube video ID or URL")
	}

	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	var id string
	switch host {
	case "youtu.be":
		id = strings.Trim(u.Path, "/")
	case "youtube.com", "m.youtube.com", "music.youtube.com":
		if v := u.Query().Get("v"); v != "" {
			id = v
		} else {
			parts := strings.Split(strings.Trim(u.Path, "/"), "/")
			for i, part := range parts {
				if (part == "live" || part == "shorts" || part == "embed") && i+1 < len(parts) {
					id = parts[i+1]
					break
				}
			}
		}
	}
	if id == "" || !youtubeVideoIDRE.MatchString(id) {
		return "", errors.New("invalid YouTube video ID or URL")
	}
	return id, nil
}

func validHexColor(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// YouTube Data API v3 live chat (read-only)
// ---------------------------------------------------------------------------

func parseYouTubePollSeconds(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultYouTubePollSeconds, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < minYouTubePollSeconds || n > maxYouTubePollSeconds {
		return 0, fmt.Errorf("must be between %d and %d seconds", minYouTubePollSeconds, maxYouTubePollSeconds)
	}
	return n, nil
}

// effectiveYouTubePollInterval honors the API's recommended polling interval
// but never polls faster than the configured number of seconds.
func effectiveYouTubePollInterval(recommendedMillis, configuredSeconds int) time.Duration {
	interval := time.Duration(recommendedMillis) * time.Millisecond
	if interval < minYouTubePollDuration {
		interval = minYouTubePollDuration
	}
	if interval > maxYouTubePollDuration {
		interval = maxYouTubePollDuration
	}
	configured := time.Duration(configuredSeconds) * time.Second
	if configured < minYouTubePollDuration {
		configured = minYouTubePollDuration
	}
	if configured > interval {
		interval = configured
	}
	if interval > maxYouTubePollDuration {
		interval = maxYouTubePollDuration
	}
	return interval
}

func nextYouTubeQuotaReset(now time.Time) time.Time {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		loc = time.FixedZone("PT", -8*60*60)
	}
	t := now.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
}

func (m *chatManager) waitForYouTubeQuota(ctx context.Context, videoID, apiKey string, err error) bool {
	reset := nextYouTubeQuotaReset(time.Now())
	text := redactAPIkey(err.Error(), apiKey)
	m.setStatus("youtube", "quota exceeded")
	log.Printf("chat: youtube %q: %s; pausing until %s", videoID, text, reset.Format(time.RFC3339))
	wait := time.Until(reset) + time.Minute
	if wait < time.Minute {
		wait = time.Minute
	}
	return sleepCtx(ctx, wait)
}

// isYouTubeQuotaError reports whether the API rejected the request because
// the project's daily quota is exhausted. The API error body (included by
// apiErrorSnippet) contains the word "quota" in Google's message.
func isYouTubeQuotaError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "quota")
}

func (m *chatManager) reportYouTubeError(videoID, apiKey string, err error) {
	text := redactAPIkey(err.Error(), apiKey)
	log.Printf("chat: youtube %q: %s", videoID, text)
	m.setStatus("youtube", "error: "+text)
}

func (m *chatManager) runYouTube(ctx context.Context, videoID, apiKey string, pollSeconds int) {
	client := &http.Client{Timeout: 20 * time.Second}
	backoff := 10 * time.Second
	pageFailures := 0
	// Mark only the very first page for this video as backlog. Reconnects and
	// source-only restarts publish unseen messages normally so the overlay
	// does not miss them.
	firstSession := m.youtubeSeenCount(videoID) == 0

	for ctx.Err() == nil {
		liveChatID := m.youtubeChatID(videoID)
		if liveChatID == "" {
			var err error
			liveChatID, err = fetchYouTubeLiveChatID(ctx, client, videoID, apiKey)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if isYouTubeQuotaError(err) {
					if !m.waitForYouTubeQuota(ctx, videoID, apiKey, err) {
						return
					}
					continue
				}
				m.reportYouTubeError(videoID, apiKey, err)
				if !sleepCtx(ctx, backoff) {
					return
				}
				if backoff < 60*time.Second {
					backoff *= 2
					if backoff > 60*time.Second {
						backoff = 60 * time.Second
					}
				}
				continue
			}
			m.setYouTubeChatID(videoID, liveChatID)
		}

		m.setStatus("youtube", "connected")
		backoff = 10 * time.Second

		pageToken := ""
		firstPage := true
		for ctx.Err() == nil {
			msgs, next, interval, offline, err := fetchYouTubeChatPage(ctx, client, liveChatID, apiKey, pageToken, pollSeconds)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if isYouTubeQuotaError(err) {
					if !m.waitForYouTubeQuota(ctx, videoID, apiKey, err) {
						return
					}
					break
				}
				m.reportYouTubeError(videoID, apiKey, err)
				pageFailures++
				if pageFailures >= 3 {
					m.clearYouTubeChatID(videoID)
					pageFailures = 0
				}
				break
			}
			pageFailures = 0
			pageToken = next
			backlog := firstSession && firstPage
			for _, msg := range msgs {
				if !m.markYouTubeSeen(videoID, msg.ID) {
					continue
				}
				// The first poll returns the backlog. Mark it so overlays can
				// avoid dumping old messages on stream.
				msg.History = backlog
				m.hub.Publish(msg)
			}
			firstPage = false
			firstSession = false

			if offline {
				m.setStatus("youtube", "stream offline")
				m.clearYouTubeChatID(videoID)
				break
			}
			if !sleepCtx(ctx, interval) {
				return
			}
		}

		if !sleepCtx(ctx, backoff) {
			return
		}
	}
}

type youtubeVideoList struct {
	Items []struct {
		LiveStreamingDetails struct {
			ActiveLiveChatID string `json:"activeLiveChatId"`
		} `json:"liveStreamingDetails"`
	} `json:"items"`
}

func fetchYouTubeLiveChatID(ctx context.Context, client *http.Client, videoID, apiKey string) (string, error) {
	q := url.Values{}
	q.Set("part", "liveStreamingDetails")
	q.Set("id", videoID)
	q.Set("key", apiKey)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, youtubeAPIBase+"/videos?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("youtube videos API: %s: %s", resp.Status, apiErrorSnippet(body))
	}

	var out youtubeVideoList
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("decode youtube videos response: %w", err)
	}
	if len(out.Items) == 0 {
		return "", fmt.Errorf("video %s not found", videoID)
	}
	chatID := out.Items[0].LiveStreamingDetails.ActiveLiveChatID
	if chatID == "" {
		return "", errors.New("video has no active live chat (is the stream live?)")
	}
	return chatID, nil
}

type youtubeChatPage struct {
	NextPageToken         string `json:"nextPageToken"`
	PollingIntervalMillis int    `json:"pollingIntervalMillis"`
	OfflineAt             string `json:"offlineAt"`
	Items                 []struct {
		ID      string `json:"id"`
		Snippet struct {
			DisplayMessage string `json:"displayMessage"`
			PublishedAt    string `json:"publishedAt"`
		} `json:"snippet"`
		AuthorDetails struct {
			DisplayName     string `json:"displayName"`
			IsChatOwner     bool   `json:"isChatOwner"`
			IsChatModerator bool   `json:"isChatModerator"`
			IsChatSponsor   bool   `json:"isChatSponsor"`
		} `json:"authorDetails"`
	} `json:"items"`
}

func fetchYouTubeChatPage(ctx context.Context, client *http.Client, liveChatID, apiKey, pageToken string, pollSeconds int) ([]ChatMessage, string, time.Duration, bool, error) {
	q := url.Values{}
	q.Set("liveChatId", liveChatID)
	q.Set("part", "snippet,authorDetails")
	q.Set("maxResults", "2000")
	q.Set("key", apiKey)
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, youtubeAPIBase+"/liveChat/messages?"+q.Encode(), nil)
	if err != nil {
		return nil, "", 0, false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", 0, false, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, "", 0, false, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", 0, false, fmt.Errorf("youtube liveChat API: %s: %s", resp.Status, apiErrorSnippet(body))
	}

	var page youtubeChatPage
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, "", 0, false, fmt.Errorf("decode youtube liveChat response: %w", err)
	}

	msgs := make([]ChatMessage, 0, len(page.Items))
	for _, item := range page.Items {
		text := item.Snippet.DisplayMessage
		if text == "" {
			continue
		}
		author := item.AuthorDetails.DisplayName
		if author == "" {
			author = "YouTube user"
		}
		t, err := time.Parse(time.RFC3339, item.Snippet.PublishedAt)
		if err != nil {
			t = time.Now()
		}
		msgs = append(msgs, ChatMessage{
			ID:       item.ID,
			Platform: "youtube",
			Author:   author,
			Text:     text,
			Time:     t.UTC().Format(time.RFC3339),
			Mod:      item.AuthorDetails.IsChatModerator || item.AuthorDetails.IsChatOwner,
			Sub:      item.AuthorDetails.IsChatSponsor,
		})
	}

	interval := effectiveYouTubePollInterval(page.PollingIntervalMillis, pollSeconds)

	return msgs, page.NextPageToken, interval, page.OfflineAt != "", nil
}

// apiErrorSnippet extracts Google's error message without leaking the request
// URL (which contains the API key).
func apiErrorSnippet(body []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		return parsed.Error.Message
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
