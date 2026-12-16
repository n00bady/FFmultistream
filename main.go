package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"
)

func main() {
	addr := flag.String("uiaddr", "0.0.0.0:8765", "address (host:port) to bind the web UI on")
	openBrowser := flag.Bool("open", true, "open the UI in the default browser on start")
	flag.Parse()

	if ffmpegPath, err := exec.LookPath("ffmpeg"); err != nil {
		log.Fatalf("cannot find ffmpeg: %v", err)
	} else {
		log.Println("Found ffmpeg on: ", ffmpegPath)
	}

	state, err := initApp()
	if err != nil {
		log.Fatalf("initialization failed: %v", err)
	}

	tpl, err := loadTemplates()
	if err != nil {
		log.Fatalf("template loading failed: %v", err)
	}

	srv := newServer(state, tpl)
	defer srv.Close()

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	// Wake long-lived SSE handlers so Shutdown does not wait for OBS overlays
	// to disconnect on their own.
	httpServer.RegisterOnShutdown(srv.signalShutdown)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigChan
		log.Println("Termination signal received, stopping FFmpeg and shutting down...")

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// Stop ffmpeg while the HTTP server drains: ffmpeg can take up to
		// ffmpegStopGrace to exit after SIGINT.
		stopped := make(chan struct{})
		go func() {
			state.Stop()
			close(stopped)
		}()

		// Stop accepting requests
		if err := httpServer.Shutdown(ctx); err != nil {
			log.Println("http server shutdown error: ", err)
			_ = httpServer.Close()
		}

		select {
		case <-stopped:
		case <-ctx.Done():
			log.Println("timed out waiting for FFmpeg to stop")
		}
	}()

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("cannot listen on %s: %v", *addr, err)
	}
	defer ln.Close()

	url := "http://" + browserHost(*addr)
	log.Printf("FFmultistream UI is listening on %s", url)
	if *openBrowser {
		go func() {
			if err := tryOpenBrowser(url); err != nil {
				log.Printf("could not open browser automatically: %v (visit %s)", err, url)
			}
		}()
	}

	if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("http server error: %v", err)
	}

	state.Stop()
	log.Println("Goodbye.")
}

func initApp() (*AppState, error) {
	config, err := LoadConfig()
	if err != nil {
		return nil, err
	}
	return newAppState(config), nil
}

func browserHost(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		return net.JoinHostPort("127.0.0.1", port)
	}
	return addr
}

func tryOpenBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		return fmt.Errorf("where excactly are you trying to run this ?")
	}
	if err := cmd.Start(); err != nil {
		log.Printf("could not open browser automatically: %v (visit %s)", err, url)
		return err
	}
	cmd.Wait()

	return nil
}
