package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const emoteHTTPTimeout = 15 * time.Second

var emoteHTTPClient = &http.Client{Timeout: emoteHTTPTimeout}

var errEmoteNotFound = errors.New("emote resource not found")

// emoteStore keeps the global and channel emote maps. Channel emotes take
// precedence when both define the same code.
//
// gen changes only when the whole manager restarts, so a Twitch connector can
// tell whether its ROOMSTATE still belongs to the current configuration. load
// changes on every emote refresh and is used to discard fetches that started
// before the settings changed.
type emoteStore struct {
	mu          sync.RWMutex
	gen         uint64
	load        uint64
	cfg         ChatConfig
	global      map[string]string
	channel     map[string]string
	channelName string
	twitchID    string
}

func newEmoteStore() *emoteStore {
	return &emoteStore{
		global:  make(map[string]string),
		channel: make(map[string]string),
	}
}

// reset clears the current emotes and starts a new load generation. The
// Twitch ID is kept while the configured channel stays the same so a settings
// refresh does not need to wait for another IRC ROOMSTATE.
func (s *emoteStore) reset(cfg ChatConfig, newConnectorGen bool) (gen, load uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if newConnectorGen {
		s.gen++
	}
	s.load++
	s.cfg = cfg
	s.global = make(map[string]string)
	s.channel = make(map[string]string)
	if cfg.TwitchChannel != s.channelName {
		s.channelName = cfg.TwitchChannel
		s.twitchID = ""
	}
	return s.gen, s.load
}

func (s *emoteStore) mergeGlobal(load uint64, found map[string]string) {
	if len(found) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if load != s.load {
		return
	}
	maps.Copy(s.global, found)
}

func (s *emoteStore) mergeChannel(load uint64, found map[string]string) {
	if len(found) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if load != s.load {
		return
	}
	maps.Copy(s.channel, found)
}

func (s *emoteStore) currentTwitchID(gen uint64) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if gen != s.gen {
		return ""
	}
	return s.twitchID
}

// isCurrentLoad reports whether load still belongs to the active emote
// configuration. Retry loops use it to stop after the settings change.
func (s *emoteStore) isCurrentLoad(load uint64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return load == s.load
}

// channelLoadSnapshot returns everything needed to load channel emotes using
// the current settings, without relying on the values captured by a connector.
func (s *emoteStore) channelLoadSnapshot() (uint64, ChatConfig, string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.twitchID == "" {
		return 0, ChatConfig{}, "", false
	}
	return s.load, s.cfg, s.twitchID, true
}

// setTwitchID records the numeric Twitch channel ID. It reports whether the
// ID changed so the caller only has to load channel emotes once.
func (s *emoteStore) setTwitchID(gen uint64, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.gen || id == "" || s.twitchID == id {
		return false
	}
	s.twitchID = id
	return true
}

// tokenize splits text into text and emote parts. Whitespace is preserved and
// nil is returned when no emote matches so plain messages keep their compact
// wire representation.
func (s *emoteStore) tokenize(text string) []ChatPart {
	if text == "" {
		return nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.global) == 0 && len(s.channel) == 0 {
		return nil
	}

	lookup := func(word string) (string, bool) {
		if img, ok := s.channel[word]; ok && img != "" {
			return img, true
		}
		img, ok := s.global[word]
		return img, ok && img != ""
	}

	var parts []ChatPart
	var buf strings.Builder
	found := false
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		parts = append(parts, ChatPart{Type: "text", Text: buf.String()})
		buf.Reset()
	}

	for i := 0; i < len(text); {
		if isIRCWhitespace(text[i]) {
			j := i
			for j < len(text) && isIRCWhitespace(text[j]) {
				j++
			}
			buf.WriteString(text[i:j])
			i = j
			continue
		}
		j := i
		for j < len(text) && !isIRCWhitespace(text[j]) {
			j++
		}
		word := text[i:j]
		if img, ok := lookup(word); ok {
			flush()
			parts = append(parts, ChatPart{Type: "emote", URL: img, Name: word})
			found = true
		} else {
			buf.WriteString(word)
		}
		i = j
	}
	flush()

	if !found {
		return nil
	}
	return parts
}

func isIRCWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

// emoteProvider describes one third-party emote source. The global endpoint is
// available without a Twitch ID; channel endpoints need the numeric ID.
type emoteProvider struct {
	name    string
	enabled func(ChatConfig) bool
	global  func(context.Context) (map[string]string, error)
	channel func(context.Context, string) (map[string]string, error)
}

var emoteProviders = []emoteProvider{
	{
		name:    "7TV",
		enabled: func(c ChatConfig) bool { return c.Emote7TVEnabled() },
		global:  fetchSevenTVGlobal,
		channel: fetchSevenTVChannel,
	},
	{
		name:    "BTTV",
		enabled: func(c ChatConfig) bool { return c.EmoteBTTVEnabled() },
		global:  fetchBTTVGlobal,
		channel: fetchBTTVChannel,
	},
	{
		name:    "FFZ",
		enabled: func(c ChatConfig) bool { return c.EmoteFFZEnabled() },
		global:  fetchFFZGlobal,
		channel: fetchFFZChannel,
	},
}

// startEmotesLocked resets the store and kicks off the enabled emote fetches.
// newConnectorGen is true on a full restart and false for an emote-only
// refresh, which keeps the Twitch connector's generation valid.
func (m *chatManager) startEmotesLocked(ctx context.Context, cfg ChatConfig, newConnectorGen bool) uint64 {
	gen, load := m.hub.emotes.reset(cfg, newConnectorGen)

	// Emotes only matter when a chat source is configured, and skipping the
	// fetches keeps idle servers and tests off the network.
	if cfg.TwitchChannel == "" && cfg.YouTubeVideoID == "" {
		return gen
	}
	if !cfg.anyEmotesEnabled() {
		return gen
	}

	m.launchGlobalEmotes(ctx, load, cfg)
	if id := m.hub.emotes.currentTwitchID(gen); id != "" {
		m.launchChannelEmotes(ctx, load, cfg, id)
	}
	return gen
}

// RefreshEmotes reloads the emote maps without restarting the connectors.
func (m *chatManager) RefreshEmotes(cfg ChatConfig) {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if m.ctx == nil {
		return
	}
	m.startEmotesLocked(m.ctx, cfg, false)
}

// noteTwitchChannelID records the room-id from an IRC message and loads the
// channel emotes the first time it is seen.
func (m *chatManager) noteTwitchChannelID(ctx context.Context, gen uint64, tags map[string]string) {
	id := strings.TrimSpace(tags["room-id"])
	if id == "" {
		return
	}
	if m.hub.emotes.setTwitchID(gen, id) {
		m.reloadChannelEmotes(ctx)
	}
}

// reloadChannelEmotes loads channel emotes using the store's current settings
// and Twitch ID. It is called when ROOMSTATE supplies the ID and also picks
// up any emote toggles changed while the IRC connection was starting.
func (m *chatManager) reloadChannelEmotes(ctx context.Context) {
	load, cfg, id, ok := m.hub.emotes.channelLoadSnapshot()
	if !ok {
		return
	}
	m.launchChannelEmotes(ctx, load, cfg, id)
}

func (m *chatManager) launchGlobalEmotes(ctx context.Context, load uint64, cfg ChatConfig) {
	for _, p := range emoteProviders {
		if !p.enabled(cfg) {
			continue
		}
		p := p
		go m.loadEmoteSource(ctx, load, p.name+" global", p.global, m.hub.emotes.mergeGlobal)
	}
}

func (m *chatManager) launchChannelEmotes(ctx context.Context, load uint64, cfg ChatConfig, twitchID string) {
	for _, p := range emoteProviders {
		if !p.enabled(cfg) {
			continue
		}
		p := p
		fetch := func(ctx context.Context) (map[string]string, error) {
			return p.channel(ctx, twitchID)
		}
		go m.loadEmoteSource(ctx, load, p.name+" channel", fetch, m.hub.emotes.mergeChannel)
	}
}

// loadEmoteSource retries transient API failures with backoff. A definitive
// empty result (channel without emotes) succeeds immediately.
func (m *chatManager) loadEmoteSource(ctx context.Context, load uint64, label string, fetch func(context.Context) (map[string]string, error), merge func(uint64, map[string]string)) {
	backoff := 5 * time.Second
	for {
		found, err := fetch(ctx)
		if err == nil {
			merge(load, found)
			return
		}
		if ctx.Err() != nil || !m.hub.emotes.isCurrentLoad(load) {
			return
		}
		log.Printf("chat: load %s emotes: %v", label, err)
		if !sleepCtx(ctx, backoff) {
			return
		}
		if backoff < time.Minute {
			backoff *= 2
			if backoff > time.Minute {
				backoff = time.Minute
			}
		}
	}
}

func getEmoteJSON(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "FFmultistream chat")

	resp, err := emoteHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
	case http.StatusNotFound, http.StatusNoContent:
		return errEmoteNotFound
	default:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(snippet)))
	}
}

// ---------------------------------------------------------------------------
// 7TV
// ---------------------------------------------------------------------------

type sevenTVFile struct {
	Name string `json:"name"`
}

type sevenTVEmote struct {
	Name string `json:"name"`
	Data struct {
		Host struct {
			URL   string        `json:"url"`
			Files []sevenTVFile `json:"files"`
		} `json:"host"`
	} `json:"data"`
}

type sevenTVSet struct {
	Emotes []sevenTVEmote `json:"emotes"`
}

type sevenTVUser struct {
	EmoteSet sevenTVSet `json:"emote_set"`
}

func fetchSevenTVGlobal(ctx context.Context) (map[string]string, error) {
	var set sevenTVSet
	err := getEmoteJSON(ctx, "https://7tv.io/v3/emote-sets/global", &set)
	if errors.Is(err, errEmoteNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sevenTVMap(set.Emotes), nil
}

func fetchSevenTVChannel(ctx context.Context, twitchID string) (map[string]string, error) {
	var user sevenTVUser
	err := getEmoteJSON(ctx, "https://7tv.io/v3/users/twitch/"+url.PathEscape(twitchID), &user)
	if errors.Is(err, errEmoteNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sevenTVMap(user.EmoteSet.Emotes), nil
}

func sevenTVMap(emotes []sevenTVEmote) map[string]string {
	if len(emotes) == 0 {
		return nil
	}
	out := make(map[string]string, len(emotes))
	for _, e := range emotes {
		name := strings.TrimSpace(e.Name)
		if name == "" {
			continue
		}
		if img := sevenTVImageURL(e); img != "" {
			out[name] = img
		}
	}
	return out
}

func sevenTVImageURL(e sevenTVEmote) string {
	host := strings.TrimSpace(e.Data.Host.URL)
	if host == "" || len(e.Data.Host.Files) == 0 {
		return ""
	}
	switch {
	case strings.HasPrefix(host, "//"):
		host = "https:" + host
	case !strings.HasPrefix(host, "http"):
		host = "https://" + host
	}

	name := ""
	for _, f := range e.Data.Host.Files {
		if f.Name == "2x.webp" {
			name = f.Name
			break
		}
	}
	if name == "" {
		for _, f := range e.Data.Host.Files {
			if strings.HasPrefix(f.Name, "2x.") {
				name = f.Name
				break
			}
		}
	}
	if name == "" {
		name = e.Data.Host.Files[0].Name
	}
	if name == "" {
		return ""
	}
	return strings.TrimRight(host, "/") + "/" + name
}

// ---------------------------------------------------------------------------
// BetterTTV
// ---------------------------------------------------------------------------

type bttvEmote struct {
	ID        string `json:"id"`
	Code      string `json:"code"`
	ImageType string `json:"imageType"`
}

type bttvUser struct {
	ChannelEmotes []bttvEmote `json:"channelEmotes"`
	SharedEmotes  []bttvEmote `json:"sharedEmotes"`
}

func fetchBTTVGlobal(ctx context.Context) (map[string]string, error) {
	var list []bttvEmote
	err := getEmoteJSON(ctx, "https://api.betterttv.net/3/cached/emotes/global", &list)
	if errors.Is(err, errEmoteNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return bttvMap(list), nil
}

func fetchBTTVChannel(ctx context.Context, twitchID string) (map[string]string, error) {
	var user bttvUser
	err := getEmoteJSON(ctx, "https://api.betterttv.net/3/cached/users/twitch/"+url.PathEscape(twitchID), &user)
	if errors.Is(err, errEmoteNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return bttvMap(append(user.ChannelEmotes, user.SharedEmotes...)), nil
}

func bttvMap(emotes []bttvEmote) map[string]string {
	if len(emotes) == 0 {
		return nil
	}
	out := make(map[string]string, len(emotes))
	for _, e := range emotes {
		code := strings.TrimSpace(e.Code)
		if code == "" {
			continue
		}
		if img := bttvImageURL(e); img != "" {
			out[code] = img
		}
	}
	return out
}

func bttvImageURL(e bttvEmote) string {
	if e.ID == "" {
		return ""
	}
	ext := strings.ToLower(strings.TrimSpace(e.ImageType))
	switch ext {
	case "png", "gif", "webp":
	default:
		ext = "png"
	}
	return "https://cdn.betterttv.net/emote/" + url.PathEscape(e.ID) + "/2x." + ext
}

// ---------------------------------------------------------------------------
// FrankerFaceZ
// ---------------------------------------------------------------------------

type ffzEmote struct {
	Name string            `json:"name"`
	URLs map[string]string `json:"urls"`
}

type ffzSet struct {
	Emoticons []ffzEmote `json:"emoticons"`
}

type ffzSets struct {
	Sets map[string]ffzSet `json:"sets"`
}

func fetchFFZGlobal(ctx context.Context) (map[string]string, error) {
	var sets ffzSets
	err := getEmoteJSON(ctx, "https://api.frankerfacez.com/v1/set/global", &sets)
	if errors.Is(err, errEmoteNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ffzMap(sets), nil
}

func fetchFFZChannel(ctx context.Context, twitchID string) (map[string]string, error) {
	var sets ffzSets
	err := getEmoteJSON(ctx, "https://api.frankerfacez.com/v1/room/id/"+url.PathEscape(twitchID), &sets)
	if errors.Is(err, errEmoteNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ffzMap(sets), nil
}

func ffzMap(sets ffzSets) map[string]string {
	var out map[string]string
	for _, set := range sets.Sets {
		for _, e := range set.Emoticons {
			name := strings.TrimSpace(e.Name)
			if name == "" {
				continue
			}
			img := ffzImageURL(e)
			if img == "" {
				continue
			}
			if out == nil {
				out = make(map[string]string, len(set.Emoticons))
			}
			out[name] = img
		}
	}
	return out
}

func ffzImageURL(e ffzEmote) string {
	for _, key := range []string{"2", "1", "4"} {
		img := strings.TrimSpace(e.URLs[key])
		if img == "" {
			continue
		}
		if strings.HasPrefix(img, "//") {
			img = "https:" + img
		}
		// The URLs are supplied by a third party; only let the browser load
		// ordinary HTTP(S) images.
		if strings.HasPrefix(img, "https://") || strings.HasPrefix(img, "http://") {
			return img
		}
	}
	return ""
}
