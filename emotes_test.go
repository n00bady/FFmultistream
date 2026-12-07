package main

import (
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
)

func TestChatHubAddsEmoteParts(t *testing.T) {
	hub := newChatHub()
	hub.emotes.global = map[string]string{"KEKW": "https://cdn.example/kekw.webp"}

	ch, unsubscribe, _ := hub.Subscribe()
	defer unsubscribe()

	hub.Publish(ChatMessage{Platform: "twitch", Author: "a", Text: "hi KEKW"})

	select {
	case msg := <-ch:
		if len(msg.Parts) != 2 {
			t.Fatalf("parts = %#v", msg.Parts)
		}
		if msg.Parts[0].Type != "text" || msg.Parts[0].Text != "hi " {
			t.Errorf("text part = %#v", msg.Parts[0])
		}
		if msg.Parts[1].Type != "emote" || msg.Parts[1].Name != "KEKW" {
			t.Errorf("emote part = %#v", msg.Parts[1])
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for message")
	}
}

func TestEmoteStoreTokenize(t *testing.T) {
	store := newEmoteStore()
	store.global = map[string]string{
		"KEKW":   "https://cdn.example/kekw.webp",
		"catJAM": "https://cdn.example/catjam.webp",
	}
	store.channel = map[string]string{
		"KEKW": "https://cdn.example/channel-kekw.webp",
	}

	parts := store.tokenize("hello KEKW world")
	if len(parts) != 3 {
		t.Fatalf("parts = %#v, want 3 parts", parts)
	}
	if parts[0].Type != "text" || parts[0].Text != "hello " {
		t.Errorf("part 0 = %#v", parts[0])
	}
	if parts[1].Type != "emote" || parts[1].Name != "KEKW" || parts[1].URL != "https://cdn.example/channel-kekw.webp" {
		t.Errorf("part 1 = %#v", parts[1])
	}
	if parts[2].Type != "text" || parts[2].Text != " world" {
		t.Errorf("part 2 = %#v", parts[2])
	}

	if got := store.tokenize("hello there"); got != nil {
		t.Errorf("text without emotes should return nil, got %#v", got)
	}

	only := store.tokenize("KEKW")
	if len(only) != 1 || only[0].Type != "emote" {
		t.Fatalf("only-emote parts = %#v", only)
	}

	multi := store.tokenize("KEKW\ncatJAM")
	if len(multi) != 3 {
		t.Fatalf("multi parts = %#v, want 3", multi)
	}
	if multi[1].Type != "text" || multi[1].Text != "\n" {
		t.Errorf("whitespace part = %#v", multi[1])
	}
}

func TestEmoteStoreIgnoresStaleLoads(t *testing.T) {
	store := newEmoteStore()
	cfg := ChatConfig{TwitchChannel: "chan"}
	_, oldLoad := store.reset(cfg, true)
	_, newLoad := store.reset(cfg, false)
	if oldLoad == newLoad {
		t.Fatal("load generation did not advance")
	}

	store.mergeGlobal(oldLoad, map[string]string{"old": "https://cdn.example/old"})
	store.mergeGlobal(newLoad, map[string]string{"new": "https://cdn.example/new"})

	if _, ok := store.global["old"]; ok {
		t.Error("stale load leaked into the store")
	}
	if _, ok := store.global["new"]; !ok {
		t.Error("current load was not merged")
	}
}

func TestEmoteStoreKeepsTwitchID(t *testing.T) {
	store := newEmoteStore()
	cfg := ChatConfig{TwitchChannel: "chan"}
	gen, _ := store.reset(cfg, true)
	if !store.setTwitchID(gen, "123") {
		t.Fatal("setTwitchID should report a change")
	}
	if store.setTwitchID(gen, "123") {
		t.Error("setting the same ID should not report a change")
	}

	// An emote-only refresh keeps the connector generation and the ID so
	// channel emotes can reload without waiting for IRC.
	gen, _ = store.reset(cfg, false)
	if got := store.currentTwitchID(gen); got != "123" {
		t.Errorf("twitch ID = %q, want 123", got)
	}

	// A full restart rejects the old connector's ROOMSTATE generation.
	gen, _ = store.reset(cfg, true)
	if store.setTwitchID(gen-1, "456") {
		t.Error("stale connector generation should be rejected")
	}
	if got := store.currentTwitchID(gen); got != "123" {
		t.Errorf("twitch ID after restart = %q, want 123", got)
	}

	// New channel: the old ID must not be reused.
	gen, _ = store.reset(ChatConfig{TwitchChannel: "other"}, true)
	if got := store.currentTwitchID(gen); got != "" {
		t.Errorf("twitch ID after channel change = %q, want empty", got)
	}
}

func TestChatConfigEmoteDefaults(t *testing.T) {
	var cfg ChatConfig
	if !cfg.Emote7TVEnabled() || !cfg.EmoteBTTVEnabled() || !cfg.EmoteFFZEnabled() {
		t.Error("nil Emotes should default to all providers enabled")
	}
	if !cfg.anyEmotesEnabled() {
		t.Error("default config should enable emotes")
	}

	cfg.Emotes = &EmoteConfig{}
	if cfg.Emote7TVEnabled() || cfg.EmoteBTTVEnabled() || cfg.EmoteFFZEnabled() {
		t.Error("explicitly disabled providers should stay disabled")
	}
	if cfg.anyEmotesEnabled() {
		t.Error("all-disabled config should report no emotes")
	}
}

func TestConfigEmotesRoundTrip(t *testing.T) {
	cfg := Config{
		Chat: ChatConfig{
			OverlayToken: "token",
			OverlayTheme: "default",
			Emotes:       &EmoteConfig{SevenTV: true, BTTV: false, FFZ: true},
		},
	}
	data, err := toml.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var out Config
	if err := toml.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, data)
	}
	if out.Chat.Emotes == nil {
		t.Fatalf("emotes missing after round-trip:\n%s", data)
	}
	if !out.Chat.Emote7TVEnabled() || out.Chat.EmoteBTTVEnabled() || !out.Chat.EmoteFFZEnabled() {
		t.Errorf("emote flags = %#v", out.Chat.Emotes)
	}
}

func TestSevenTVImageURL(t *testing.T) {
	e := sevenTVEmote{Name: "peepoClap"}
	e.Data.Host.URL = "//cdn.7tv.app/emote/abc"
	e.Data.Host.Files = []sevenTVFile{
		{Name: "1x.webp"},
		{Name: "2x.webp"},
		{Name: "4x.webp"},
	}
	if got, want := sevenTVImageURL(e), "https://cdn.7tv.app/emote/abc/2x.webp"; got != want {
		t.Errorf("sevenTVImageURL = %q, want %q", got, want)
	}

	e.Data.Host.Files = []sevenTVFile{{Name: "2x.gif"}, {Name: "1x.gif"}}
	if got, want := sevenTVImageURL(e), "https://cdn.7tv.app/emote/abc/2x.gif"; got != want {
		t.Errorf("fallback image = %q, want %q", got, want)
	}
}

func TestBTTVImageURL(t *testing.T) {
	if got, want := bttvImageURL(bttvEmote{ID: "abc", ImageType: "gif"}), "https://cdn.betterttv.net/emote/abc/2x.gif"; got != want {
		t.Errorf("bttv gif = %q, want %q", got, want)
	}
	if got, want := bttvImageURL(bttvEmote{ID: "abc"}), "https://cdn.betterttv.net/emote/abc/2x.png"; got != want {
		t.Errorf("bttv default = %q, want %q", got, want)
	}
	if got := bttvImageURL(bttvEmote{}); got != "" {
		t.Errorf("bttv empty = %q, want empty", got)
	}
}

func TestFFZImageURL(t *testing.T) {
	e := ffzEmote{Name: "WideHard", URLs: map[string]string{
		"1": "https://cdn.frankerfacez.com/emote/1/1",
		"2": "https://cdn.frankerfacez.com/emote/1/2",
		"4": "https://cdn.frankerfacez.com/emote/1/4",
	}}
	if got, want := ffzImageURL(e), "https://cdn.frankerfacez.com/emote/1/2"; got != want {
		t.Errorf("ffz image = %q, want %q", got, want)
	}

	e.URLs = map[string]string{"1": "https://cdn.frankerfacez.com/emote/1/1"}
	if got, want := ffzImageURL(e), "https://cdn.frankerfacez.com/emote/1/1"; got != want {
		t.Errorf("ffz fallback = %q, want %q", got, want)
	}
}
