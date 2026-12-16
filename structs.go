package main

import (
	"context"
	"sync"
)

type Destination struct {
	RTMP    string `toml:"RTMP"`
	Key     string `toml:"Key"`
	Enabled bool   `toml:"Enabled"`
}

type Origin struct {
	ID           string        `toml:"ID"`
	URL          string        `toml:"URL"`
	Destinations []Destination `toml:"Destinations"`
}

type Config struct {
	Origins  []Origin   `toml:"Origins"`
	Username string     `toml:"Username"`
	Password string     `toml:"Password"`
	Chat     ChatConfig `toml:"Chat"`

	// Legacy fields (read-only) used for one-shot migration from the
	// previous single-origin schema.
	LegacyOrigin       string   `toml:"Origin,omitempty"`
	LegacyDestinations []string `toml:"Destinations,omitempty"`
	LegacyKeys         []string `toml:"Keys,omitempty"`
	LegacyEnabled      []bool   `toml:"Enabled,omitempty"`
}

// ChatConfig holds the read-only Twitch/Kick/YouTube chat settings.
type ChatConfig struct {
	TwitchChannel       string       `toml:"TwitchChannel"`
	KickChannel         string       `toml:"KickChannel"`
	YouTubeVideoID      string       `toml:"YouTubeVideoID"`
	YouTubeAPIKey       string       `toml:"YouTubeAPIKey"`
	YouTubePollInterval string       `toml:"YoutubePollInterval"`
	OverlayToken        string       `toml:"OverlayToken"`
	OverlayTheme        string       `toml:"OverlayTheme"`
	Emotes              *EmoteConfig `toml:"Emotes,omitempty"`
}

// EmoteConfig toggles the third-party emote providers used by chat and the
// OBS overlay.
type EmoteConfig struct {
	SevenTV bool `toml:"SevenTV"`
	BTTV    bool `toml:"BTTV"`
	FFZ     bool `toml:"FFZ"`
}

// Emote7TVEnabled reports whether 7TV emotes are enabled. A missing Emotes
// block (older configs) is treated as "all providers enabled".
func (c ChatConfig) Emote7TVEnabled() bool {
	return c.Emotes == nil || c.Emotes.SevenTV
}

func (c ChatConfig) EmoteBTTVEnabled() bool {
	return c.Emotes == nil || c.Emotes.BTTV
}

func (c ChatConfig) EmoteFFZEnabled() bool {
	return c.Emotes == nil || c.Emotes.FFZ
}

func (c ChatConfig) anyEmotesEnabled() bool {
	return c.Emote7TVEnabled() || c.EmoteBTTVEnabled() || c.EmoteFFZEnabled()
}

type OriginRuntime struct {
	mu       sync.Mutex
	origin   Origin
	cancel   context.CancelFunc
	running  bool
	phase    ffmpegPhase
	lastErr  string
	deleting bool
	done     chan struct{}
	logs     *ringBuffer
}

type AppState struct {
	mu       sync.RWMutex
	origins  map[string]*OriginRuntime
	order    []string
	username string
	password string
	chat     ChatConfig
	closed   bool
}

type ringBuffer struct {
	mu    sync.Mutex
	lines []string
	head  int
	size  int
}

func newRingBuffer(max int) *ringBuffer {
	return &ringBuffer{lines: make([]string, max)}
}

func (r *ringBuffer) Append(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines[r.head] = line
	r.head = (r.head + 1) % len(r.lines)
	if r.size < len(r.lines) {
		r.size++
	}
}

func (r *ringBuffer) Snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, r.size)
	start := r.head - r.size
	if start < 0 {
		start += len(r.lines)
	}
	for i := 0; i < r.size; i++ {
		out[i] = r.lines[(start+i)%len(r.lines)]
	}
	return out
}
