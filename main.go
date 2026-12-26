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
	"sync"
	"syscall"
	"time"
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
		resp := cache.Response()
		statusCode := http.StatusOK
		if resp.Status != "ok" {
			statusCode = http.StatusServiceUnavailable
		}
		writeJSON(w, statusCode, resp)
	})
	return mux
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")

	payload, err := json.Marshal(v)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"status":"error"}`))
		return
	}
	w.WriteHeader(statusCode)
	_, _ = w.Write(payload)
}

func main() {
	if earlyCfg, err := ParseConfig(os.Args[1:], nil); err == nil {
		if earlyCfg.ShowHelp {
			PrintUsage(os.Stdout)
			return
		}
		if earlyCfg.ShowVersion {
			fmt.Println(formatVersion())
			return
		}
	}

	dotEnv, err := readDotEnv(".env")
	if err != nil {
		log.Fatalf("load .env: %v", err)
	}

	cfg, err := ParseConfig(os.Args[1:], envWithDotEnv(os.LookupEnv, dotEnv))
	if err != nil {
		log.Fatalf("config error: %v", err)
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

	// Run initial poll synchronously before accepting HTTP traffic so first requests see live quota.
	cache.PollOnce(ctx)
	if ctx.Err() != nil {
		return
	}

	var pollWG sync.WaitGroup
	pollWG.Add(1)
	go func() {
		defer pollWG.Done()
		cache.RunTicker(ctx, cfg.PollInterval)
	}()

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
		stop()
		pollWG.Wait()
		if err != nil {
			log.Fatalf("server error: %v", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown error: %v", err)
		}
		pollWG.Wait()
	}
}
