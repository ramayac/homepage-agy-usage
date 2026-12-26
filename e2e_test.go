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
	_ = ln.Close()
	return port
}

func TestBinaryE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-binary E2E test in short mode")
	}

	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "homepage-agy-usage")

	buildCmd := exec.Command("go", "build",
		"-ldflags", "-X main.version=v0.1.0-e2e -X main.commit=abc1234 -X main.date=2026-12-26T00:00:00Z",
		"-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build binary failed: %v\n%s", err, string(out))
	}

	// 1. Verify --version
	verOut, err := exec.Command(binPath, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("--version failed: %v\n%s", err, string(verOut))
	}
	wantVer := "homepage-agy-usage v0.1.0-e2e (abc1234, 2026-12-26T00:00:00Z)"
	if got := strings.TrimSpace(string(verOut)); got != wantVer {
		t.Fatalf("--version = %q, want %q", got, wantVer)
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
	srvCmd.Env = append(os.Environ(), "PORT=", "AGY_BIN=")
	if err := srvCmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	defer func() {
		if srvCmd.ProcessState == nil {
			_ = srvCmd.Process.Kill()
			_ = srvCmd.Wait()
		}
	}()

	client := &http.Client{Timeout: 2 * time.Second}

	// 2. Wait for /healthz
	var health healthResponse
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/healthz")
		if err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&health)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for /healthz")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if health.Status != "ok" || health.Version != "v0.1.0-e2e" {
		t.Fatalf("/healthz = %+v", health)
	}

	// 3. Wait for healthy /usage response
	var usage UsageResponse
	deadline = time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/usage")
		if err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&usage)
			_ = resp.Body.Close()
			if usage.Status == "ok" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for healthy /usage, last=%+v", usage)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if usage.Gemini5hPercent != 84 || usage.ThirdParty5hPercent != 100 || usage.ThirdParty5hSummary != "100%" || usage.ThirdPartyWeeklyPercent != 95 {
		t.Fatalf("unexpected healthy /usage: %+v", usage)
	}
	if !strings.HasPrefix(usage.Gemini5hSummary, "84% (") {
		t.Errorf("unexpected Gemini5hSummary: %q", usage.Gemini5hSummary)
	}

	// 4. Flip mock agy to fail and wait for cache TTL to expire -> status == "error"
	if err := os.WriteFile(failMarker, []byte("1"), 0o600); err != nil {
		t.Fatalf("write fail marker: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/usage")
		if err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&usage)
			_ = resp.Body.Close()
			if usage.Status == "error" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for error /usage after cache TTL expiry, last=%+v", usage)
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
	done := make(chan error, 1)
	go func() { done <- srvCmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected clean exit on SIGTERM, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for SIGTERM shutdown")
	}
}
