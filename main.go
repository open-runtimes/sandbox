// Command sandbox serves the open-runtimes sandbox contract: exec and whole-file
// access over HTTP, scoped to a single workspace directory. One process is one
// sandbox seat, so execs are serialized.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	// In a warm pod the agent starts before its claim, to list the image
	// while it waits. Everything below reads the claim's environment.
	var listed *persister
	if fifo := os.Getenv(envWarmFIFO); fifo != "" {
		var err error
		if listed, err = warm(log, fifo, idlePersister(log)); err != nil {
			log.Error("warm", "error", err)
			os.Exit(1)
		}
	}

	workspace := env("SANDBOX_WORKSPACE", "/workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		log.Error("create workspace", "path", workspace, "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// A persistent sandbox restores before it serves: the first command must
	// see its files, and a failed restore must not leave an empty sandbox
	// that would save over its only capture.
	var persist *persister
	var err error
	if listed != nil {
		if persist, err = listed.configure(); persist == nil {
			listed.track.close()
		}
	} else {
		persist, err = newPersister(log)
	}
	if err != nil {
		log.Error("persist config", "error", err)
		os.Exit(1)
	}
	if persist != nil {
		interval, err := time.ParseDuration(env("SANDBOX_PERSIST_INTERVAL", "5m"))
		if err != nil {
			log.Error("persist config", "error", err)
			os.Exit(1)
		}
		if err := persist.start(ctx); err != nil {
			log.Error("persist", "error", err)
			os.Exit(1)
		}
		go persist.loop(ctx, interval)
	}

	handler := newServer(workspace, env("SANDBOX_SHELL", "/bin/sh"), persist)
	handler.terminal = env("SANDBOX_TERMINAL_SHELL", "")

	srv := &http.Server{
		Addr:              ":" + env("SANDBOX_PORT", "3000"),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			log.Error("shutdown", "error", err)
		}
	}()

	log.Info("listening", "addr", srv.Addr, "workspace", workspace)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("serve", "error", err)
		os.Exit(1)
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
