package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

var version = "1.0.8"

// envInt lê um inteiro de uma variável de ambiente (com valor padrão).
func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// envBool lê um booleano de uma variável de ambiente (com valor padrão).
func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

// envDuration lê uma duração de uma variável de ambiente (com valor padrão).
func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	dbPath := flag.String("db", "wacalls.db", "SQLite session database path")
	staticDir := flag.String("static", "client/dist", "static client directory (optional)")
	debug := flag.Bool("debug", false, "verbose logging")
	maxCalls := flag.Int("max-calls-per-session", envInt("WACALLS_MAX_CALLS", 1), "max concurrent calls per session (0 = unlimited)")
	waVersionURLs := flag.String("wa-version-url", os.Getenv("WACALLS_WA_VERSION_URL"), "comma-separated WhatsApp Web version JSON sources (default: WuzAPI sources)")
	record := flag.Bool("record", envBool("WACALLS_RECORD", true), "record calls (set -record=false to disable)")
	recordDir := flag.String("record-dir", os.Getenv("WACALLS_RECORD_DIR"), "directory for call recordings (default: <db dir>/recordings)")
	recordTTL := flag.Duration("record-ttl", envDuration("WACALLS_RECORD_TTL", 60*time.Minute), "recording retention before automatic deletion")
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv, err := newServer(ctx, *dbPath, *staticDir, *maxCalls, parseWAVersionURLs(*waVersionURLs), recordConfig{enabled: *record, dir: *recordDir, ttl: *recordTTL}, log)
	if err != nil {
		log.Error("startup failed", "err", err)
		os.Exit(1)
	}
	// Close recorders (via session teardown) before the store's janitor.
	if srv.recordings != nil {
		defer srv.recordings.Close()
	}
	defer srv.sessions.disconnectAll()

	if err := srv.sessions.Restore(ctx); err != nil {
		log.Error("session restore failed", "err", err)
		os.Exit(1)
	}

	httpSrv := &http.Server{Addr: *addr, Handler: srv.routes()}
	go func() {
		log.Info("HTTP server listening", "addr", *addr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server error", "err", err)
		}
	}()

	<-ctx.Done()
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}
