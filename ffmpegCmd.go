package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// ffmpegStopGrace is how long ffmpeg gets to exit after SIGINT before it is
// killed. Its graceful shutdown can block indefinitely while an RTMP
// destination is stalled, so the stop path must not wait on it forever.
const ffmpegStopGrace = 5 * time.Second

func buildFFmpegArgs(o Origin) []string {
	args := []string{
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-protocol_whitelist", "file,http,https,tcp,tls,rtmp,rtmps,crypto",
		"-listen", "1",
		"-timeout", "-1",
		"-i", o.URL,
		"-map", "0:v",
		"-map", "0:a?",
		"-c:v", "copy",
		"-c:a", "copy",
		"-f", "tee",
	}

	var teeOutputs []string
	for _, d := range o.Destinations {
		if !d.Enabled {
			continue
		}
		teeOutputs = append(teeOutputs, fmt.Sprintf("[f=flv:onfail=ignore]%s/%s", d.RTMP, d.Key))
	}
	args = append(args, strings.Join(teeOutputs, "|"))
	return args
}

func enabledCount(o Origin) int {
	n := 0
	for _, d := range o.Destinations {
		if d.Enabled {
			n++
		}
	}
	return n
}

func startFFmpeg(appState *AppState, oid string) error {
	ctx, args, logs, err := appState.BeginRun(oid)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			appState.MarkFFmpegError(oid, err.Error())
		}
		appState.MarkStopped(oid)
	}()

	for {
		if ctx.Err() != nil {
			return nil
		}
		err = runFFmpeg(ctx, appState, oid, args, logs)
		if ctx.Err() != nil {
			// The user stopped the stream or the app is shutting down.
			return nil
		}
		if err != nil {
			return err
		}

		// ffmpeg exited, which means the OBS input ended. 
		// Reopen the listener so OBS can reconnect without pressing Start.
		appState.MarkFFmpegWaiting(oid)
		log.Printf("FFmpeg [origin=%s] input ended, waiting for OBS again", oid)
	}
}

func runFFmpeg(ctx context.Context, appState *AppState, oid string, args []string, logs *ringBuffer) error {
	log.Printf("ffmpeg [origin=%s] %v", oid, args)
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.WaitDelay = ffmpegStopGrace
	cmd.Cancel = func() error {
		if runtime.GOOS == "windows" {
			return cmd.Process.Kill()
		}
		return cmd.Process.Signal(os.Interrupt)
	}

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("failed to get stderr pipe: %v", err)
	}
	cmd.Stdout = os.Stdout

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start FFmpeg: %v", err)
	}

	log.Printf("Starting FFmpeg [origin=%s] with PID: %d", oid, cmd.Process.Pid)
	go scanIntoLogs(stderrPipe, logs, func(line string) {
		if isFFmpegInputReady(line) {
			appState.MarkFFmpegRunning(oid)
		}
	})

	waitErr := cmd.Wait()
	if waitErr != nil && ctx.Err() != context.Canceled {
		return fmt.Errorf("FFmpeg exited with error: %v", waitErr)
	}
	return nil
}

// isFFmpegInputReady reports the stderr line ffmpeg prints once it has opened
// the RTMP input, which means OBS has connected and the stream is flowing.
func isFFmpegInputReady(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "Input #")
}

func scanIntoLogs(r io.Reader, buf *ringBuffer, onLine func(string)) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if buf != nil {
			buf.Append(line)
		}
		if onLine != nil {
			onLine(line)
		}
		fmt.Fprintln(os.Stderr, line)
	}
	if err := scanner.Err(); err != nil {
		log.Println("scanner error: ", err)
	}
}
