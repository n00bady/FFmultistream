package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestFFmpegReopensAfterCleanExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a shell script as a fake ffmpeg")
	}

	dir := t.TempDir()
	counter := filepath.Join(dir, "starts")
	script := filepath.Join(dir, "ffmpeg")
	body := "#!/bin/sh\necho start >> '" + counter + "'\nexec sleep 0.1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	state := newAppState(Config{Origins: []Origin{testOrigin("o1")}})
	finished := make(chan error, 1)
	go func() { finished <- startFFmpeg(state, "o1") }()

	startCount := func() int {
		data, err := os.ReadFile(counter)
		if err != nil {
			return 0
		}
		return strings.Count(string(data), "start")
	}
	waitForStarts := func(n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if startCount() >= n {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("ffmpeg started %d times, want at least %d", startCount(), n)
	}

	waitForStarts(1)
	// The fake ffmpeg exits cleanly, which must be treated as the OBS input
	// ending and followed by a new listener instead of stopping the origin.
	waitForStarts(2)

	done := state.StopOrigin("o1")
	if done == nil {
		t.Fatal("StopOrigin returned nil")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("origin did not stop after StopOrigin")
	}

	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("startFFmpeg returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("startFFmpeg did not return after stop")
	}

	after := startCount()
	time.Sleep(250 * time.Millisecond)
	if got := startCount(); got != after {
		t.Fatalf("ffmpeg restarted after stop (%d -> %d starts)", after, got)
	}
}

func TestFFmpegStopsWithError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a shell script as a fake ffmpeg")
	}

	dir := t.TempDir()
	counter := filepath.Join(dir, "starts")
	script := filepath.Join(dir, "ffmpeg")
	body := "#!/bin/sh\necho start >> '" + counter + "'\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	state := newAppState(Config{Origins: []Origin{testOrigin("o1")}})
	err := startFFmpeg(state, "o1")
	if err == nil {
		t.Fatal("startFFmpeg returned nil for a failing ffmpeg")
	}
	data, readErr := os.ReadFile(counter)
	if readErr != nil {
		t.Fatalf("read starts: %v", readErr)
	}
	if got := strings.Count(string(data), "start"); got != 1 {
		t.Fatalf("ffmpeg started %d times, want 1", got)
	}
	assertFFmpegState(t, state, "error")
}
