package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ramayac/homepage-agy-usage/internal/upgrade"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func formatVersion() string {
	return fmt.Sprintf("homepage-agy-usage %s (%s, %s)", version, commit, date)
}

type healthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

func newHandler(cache *UsageCache) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, healthResponse{
			Status:  "ok",
			Version: version,
		})
	})
	mux.HandleFunc("GET /usage", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, cache.Response())
	})
	return mux
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	payload, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"status":"error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(statusCode)
	_, _ = w.Write(payload)
}

func main() {
	if err := loadDotEnv(".env"); err != nil {
		log.Fatalf("load .env: %v", err)
	}

	cfg, err := ParseConfig(os.Args[1:], os.Getenv)
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	if cfg.ShowVersion {
		fmt.Println(formatVersion())
		return
	}

	if cfg.Upgrade {
		_, err := upgrade.RunWithOptions(upgrade.Options{
			FromSource:         cfg.FromSource,
			RequireAttestation: cfg.RequireAttestation,
			CurrentVersion:     version,
		})
		if err != nil {
			log.Fatalf("upgrade error: %v", err)
		}
		return
	}

	runner := NewAgyRunner(cfg.AgyBin, cfg.CmdTimeout)
	cache := NewUsageCache(runner, cfg.CacheTTL)

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           newHandler(cache),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go cache.StartPolling(ctx, cfg.PollInterval)

	errCh := make(chan error, 1)
	go func() {
		log.Printf("homepage-agy-usage version=%s commit=%s listening on :%s (agy_bin=%q, poll_interval=%s, cache_ttl=%s, cmd_timeout=%s)", // #nosec G706 -- startup banner quotes operator-configured path
			version, commit, cfg.Port, cfg.AgyBin, cfg.PollInterval, cfg.CacheTTL, cfg.CmdTimeout)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			log.Fatalf("server error: %v", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown error: %v", err)
		}
	}
}
