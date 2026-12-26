package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func findFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close ephemeral listener: %v", err)
	}
	return port
}

func TestBinaryE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-binary E2E test in short mode")
	}

	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "homepage-agy-usage")

	buildCmd := exec.Command("go", "build",
		"-trimpath", "-buildvcs=false",
		"-ldflags", "-s -w -X main.version=v0.1.0 -X main.commit=abc1234 -X main.date=2026-12-26T00:00:00Z",
		"-o", binPath, ".")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build binary failed: %v\n%s", err, string(out))
	}

	// 1. Verify --version and --help
	verOut, err := exec.Command(binPath, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("--version failed: %v\n%s", err, string(verOut))
	}
	wantVer := "homepage-agy-usage v0.1.0 (abc1234, 2026-12-26T00:00:00Z)"
	if got := strings.TrimSpace(string(verOut)); got != wantVer {
		t.Fatalf("--version = %q, want %q", got, wantVer)
	}

	helpOut, err := exec.Command(binPath, "--help").CombinedOutput()
	if err != nil {
		t.Fatalf("--help failed: %v\n%s", err, string(helpOut))
	}
	if !strings.Contains(string(helpOut), "Usage: homepage-agy-usage") {
		t.Fatalf("unexpected --help output: %s", string(helpOut))
	}

	// Prepare controllable mock agy script (switches from healthy to failing via marker file).
	failMarker := filepath.Join(tmpDir, "fail")
	resetTime := time.Now().UTC().Add(2*time.Hour + 15*time.Minute).Format(time.RFC3339)
	mockScript := filepath.Join(tmpDir, "mock-agy.sh")
	scriptBody := fmt.Sprintf(`#!/bin/sh
if [ -f %q ]; then
  echo "simulated agy failure" >&2
  exit 1
fi
cat <<'EOF'
{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0.84,"reset_time":"%s"},{"id":"gemini-weekly","remaining_fraction":0.64,"reset_time":"%s"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","remaining_fraction":1},{"id":"3p-weekly","remaining_fraction":0.95}]}]}}}
EOF
`, failMarker, resetTime, resetTime)
	if err := os.WriteFile(mockScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write mock agy: %v", err)
	}

	port := findFreePort(t)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	srvCmd := exec.Command(binPath,
		"--port", fmt.Sprintf("%d", port),
		"--agy-bin", mockScript,
		"--poll-interval", "200ms",
		"--cache-ttl", "600ms",
		"--cmd-timeout", "5s",
	)
	srvCmd.Env = append(os.Environ(), "AGY_USAGE_PORT=", "AGY_USAGE_BIN=")
	if err := srvCmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- srvCmd.Wait()
	}()
	cleanupDone := false
	defer func() {
		if cleanupDone {
			return
		}
		_ = srvCmd.Process.Kill()
		<-waitCh
	}()

	client := &http.Client{Timeout: 2 * time.Second}

	// 2. Wait for /healthz; because initial poll runs synchronously before ListenAndServe,
	// the very first /usage call immediately after /healthz must return HTTP 200 with populated data.
	var health healthResponse
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/healthz")
		if err == nil {
			decodeErr := json.NewDecoder(resp.Body).Decode(&health)
			_ = resp.Body.Close()
			if decodeErr == nil && resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for /healthz")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if health.Status != "ok" || health.Version != "v0.1.0" || health.Commit != "abc1234" {
		t.Fatalf("/healthz = %+v", health)
	}

	// 3. Immediate /usage check (verifies initial synchronous poll completed before serving)
	resp, err := client.Get(baseURL + "/usage")
	if err != nil {
		t.Fatalf("GET /usage failed: %v", err)
	}
	var usage UsageResponse
	if err := json.NewDecoder(resp.Body).Decode(&usage); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode healthy /usage: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || usage.Status != "ok" {
		t.Fatalf("initial /usage status=%d payload=%+v, want 200 ok", resp.StatusCode, usage)
	}
	if usage.Gemini5hPercent != 84 || usage.GeminiWeeklyPercent != 64 || usage.ThirdParty5hPercent != 100 || usage.ThirdParty5hSummary != "100%" || usage.ThirdPartyWeeklyPercent != 95 {
		t.Fatalf("unexpected healthy /usage: %+v", usage)
	}
	if !strings.HasPrefix(usage.Gemini5hSummary, "84% (") || usage.UpdatedAt == "" {
		t.Errorf("unexpected Gemini5hSummary/UpdatedAt: %+v", usage)
	}

	// 4. Flip mock agy to fail and wait for cache TTL to expire -> HTTP 503 + status == "error"
	if err := os.WriteFile(failMarker, []byte("1"), 0o600); err != nil {
		t.Fatalf("write fail marker: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/usage")
		if err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&usage)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusServiceUnavailable && usage.Status == "error" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for HTTP 503 /usage after cache TTL expiry, last=%+v", usage)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if usage.Gemini5hReset != "--" || usage.Gemini5hSummary != "--" {
		t.Errorf("expected '--' after TTL expiry, got %+v", usage)
	}

	// 5. Verify clean SIGTERM exit
	if err := srvCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	select {
	case err := <-waitCh:
		cleanupDone = true
		if err != nil {
			t.Fatalf("expected clean exit on SIGTERM, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for SIGTERM shutdown")
	}
}
