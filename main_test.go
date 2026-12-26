package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const realAgySampleJSON = `{"conversation_id":"","status":"SUCCESS","response":"Gemini Models\tWeekly Limit Remaining\t64%\t2026-12-29T22:25:48Z\nGemini Models\tFive Hour Limit Remaining\t89%\t2026-12-26T08:34:13Z\nClaude and GPT models\tWeekly Limit Remaining\t100%\t\nClaude and GPT models\tFive Hour Limit Remaining\t100%\t\n","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"cache_creation_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"description":"Quota summary","groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.6431138515472412,"reset_time":"2026-12-29T22:25:48Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.8924344778060913,"reset_time":"2026-12-26T08:34:13Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1}]}]}}}`

func TestParseUsageJSON_RealPayload(t *testing.T) {
	snap, err := ParseUsageJSON([]byte(realAgySampleJSON))
	if err != nil {
		t.Fatalf("ParseUsageJSON failed: %v", err)
	}

	if !snap.Gemini5h.Present || snap.Gemini5h.Percent != 89 {
		t.Errorf("Gemini5h = %+v, want Present=true Percent=89", snap.Gemini5h)
	}
	if want := "2026-12-26T08:34:13Z"; snap.Gemini5h.ResetAt.Format(time.RFC3339) != want {
		t.Errorf("Gemini5h.ResetAt = %q, want %q", snap.Gemini5h.ResetAt.Format(time.RFC3339), want)
	}

	if !snap.GeminiWeekly.Present || snap.GeminiWeekly.Percent != 64 {
		t.Errorf("GeminiWeekly = %+v, want Present=true Percent=64", snap.GeminiWeekly)
	}
	if want := "2026-12-29T22:25:48Z"; snap.GeminiWeekly.ResetAt.Format(time.RFC3339) != want {
		t.Errorf("GeminiWeekly.ResetAt = %q, want %q", snap.GeminiWeekly.ResetAt.Format(time.RFC3339), want)
	}

	if !snap.ThirdParty5h.Present || snap.ThirdParty5h.Percent != 100 || !snap.ThirdParty5h.ResetAt.IsZero() {
		t.Errorf("ThirdParty5h = %+v, want Present=true Percent=100 zero ResetAt", snap.ThirdParty5h)
	}
	if !snap.ThirdPartyWeekly.Present || snap.ThirdPartyWeekly.Percent != 100 || !snap.ThirdPartyWeekly.ResetAt.IsZero() {
		t.Errorf("ThirdPartyWeekly = %+v, want Present=true Percent=100 zero ResetAt", snap.ThirdPartyWeekly)
	}
}

func TestParseUsageJSON_PartialUnknownAndClamping(t *testing.T) {
	raw := `{"status":"SUCCESS","command":{"data":{"groups":[{"buckets":[
		{"id":"unknown-bucket","remaining_fraction":0.5,"reset_time":"2026-12-26T10:00:00Z"},
		{"id":"gemini-5h","remaining_fraction":1.25,"reset_time":""},
		{"id":"3p-weekly","remaining_fraction":-0.4}
	]}]}}}`

	snap, err := ParseUsageJSON([]byte(raw))
	if err != nil {
		t.Fatalf("ParseUsageJSON failed: %v", err)
	}
	if !snap.Gemini5h.Present || snap.Gemini5h.Percent != 100 || !snap.Gemini5h.ResetAt.IsZero() {
		t.Errorf("Gemini5h = %+v, want clamped 100 and empty reset", snap.Gemini5h)
	}
	if !snap.ThirdPartyWeekly.Present || snap.ThirdPartyWeekly.Percent != 0 {
		t.Errorf("ThirdPartyWeekly = %+v, want clamped 0", snap.ThirdPartyWeekly)
	}
	if snap.GeminiWeekly.Present || snap.ThirdParty5h.Present {
		t.Errorf("expected missing buckets to have Present=false: %+v", snap)
	}
}

func TestParseUsageJSON_Errors(t *testing.T) {
	oversized := make([]byte, maxAgyOutputBytes+1)
	for i := range oversized {
		oversized[i] = 'a'
	}

	tests := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: []byte("   ")},
		{name: "malformed json", data: []byte(`{"status":`)},
		{name: "non-SUCCESS status", data: []byte(`{"status":"ERROR","command":{"data":{"groups":[]}}}`)},
		{name: "no recognized buckets", data: []byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"buckets":[{"id":"other","remaining_fraction":0.5}]}]}}}`)},
		{name: "missing remaining_fraction", data: []byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"buckets":[{"id":"gemini-5h"}]}]}}}`)},
		{name: "invalid reset_time", data: []byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"buckets":[{"id":"gemini-5h","remaining_fraction":0.5,"reset_time":"not-a-date"}]}]}}}`)},
		{name: "oversized payload", data: oversized},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseUsageJSON(tc.data); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestFormatCountdownAndSummary(t *testing.T) {
	now := time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)

	countdownCases := []struct {
		name    string
		resetAt time.Time
		want    string
	}{
		{name: "empty reset", resetAt: time.Time{}, want: "--"},
		{name: "past", resetAt: now.Add(-1 * time.Minute), want: "Now"},
		{name: "exact now", resetAt: now, want: "Now"},
		{name: "under one minute", resetAt: now.Add(30 * time.Second), want: "<1m"},
		{name: "minutes", resetAt: now.Add(14*time.Minute + 20*time.Second), want: "14m"},
		{name: "hours exact", resetAt: now.Add(2 * time.Hour), want: "2h"},
		{name: "hours and minutes", resetAt: now.Add(2*time.Hour + 21*time.Minute), want: "2h 21m"},
		{name: "days exact", resetAt: now.Add(48 * time.Hour), want: "2d"},
		{name: "days and hours", resetAt: now.Add(3*24*time.Hour + 21*time.Hour + 15*time.Minute), want: "3d 21h"},
	}

	for _, tc := range countdownCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatCountdown(tc.resetAt, now); got != tc.want {
				t.Errorf("FormatCountdown = %q, want %q", got, tc.want)
			}
		})
	}

	if got := FormatSummary(BucketSnapshot{Present: true, Percent: 84, ResetAt: now.Add(2*time.Hour + 21*time.Minute)}, now); got != "84% (2h 21m)" {
		t.Errorf("FormatSummary with reset = %q, want %q", got, "84% (2h 21m)")
	}
	if got := FormatSummary(BucketSnapshot{Present: true, Percent: 100}, now); got != "100%" {
		t.Errorf("FormatSummary empty reset = %q, want %q", got, "100%")
	}
	if got := FormatSummary(BucketSnapshot{Present: false}, now); got != "--" {
		t.Errorf("FormatSummary missing = %q, want %q", got, "--")
	}
}

func TestApplyBuildInfo(t *testing.T) {
	origVer, origCommit, origDate := version, commit, date
	defer func() {
		version, commit, date = origVer, origCommit, origDate
	}()

	version, commit, date = "dev", "none", "unknown"
	applyBuildInfo(&debug.BuildInfo{
		Main: debug.Module{Version: "v0.2.0"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "1234567890abcdef"},
			{Key: "vcs.time", Value: "2026-12-26T05:00:00Z"},
		},
	})
	if version != "v0.2.0" || commit != "1234567" || date != "2026-12-26T05:00:00Z" {
		t.Fatalf("got (%q, %q, %q), want (v0.2.0, 1234567, 2026-12-26T05:00:00Z)", version, commit, date)
	}

	// Existing ldflags values must not be overwritten.
	version, commit, date = "v1.0.0", "deadbee", "2026-12-26T00:00:00Z"
	applyBuildInfo(&debug.BuildInfo{
		Main: debug.Module{Version: "v0.2.0"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "9999999999"},
			{Key: "vcs.time", Value: "2026-01-01T00:00:00Z"},
		},
	})
	if version != "v1.0.0" || commit != "deadbee" || date != "2026-12-26T00:00:00Z" {
		t.Fatalf("ldflags values overwritten: got (%q, %q, %q)", version, commit, date)
	}
}

func TestCheckExecutableFile(t *testing.T) {
	dir := t.TempDir()
	execFile := filepath.Join(dir, "run.sh")
	nonExecFile := filepath.Join(dir, "data.txt")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nonExecFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !checkExecutableFile(execFile) {
		t.Errorf("expected %s to be executable", execFile)
	}
	if checkExecutableFile(nonExecFile) {
		t.Errorf("expected %s not to be executable", nonExecFile)
	}
	if checkExecutableFile(dir) {
		t.Errorf("expected directory %s not to be executable file", dir)
	}
	if checkExecutableFile(filepath.Join(dir, "missing")) {
		t.Error("expected missing path not to be executable")
	}
}

func TestParseConfigAndDotEnvPrecedence(t *testing.T) {
	origCheck := isExecutableFile
	defer func() { isExecutableFile = origCheck }()

	t.Run("defaults when preferred agy is executable", func(t *testing.T) {
		isExecutableFile = func(path string) bool { return path == preferredAgyPath }
		cfg, err := ParseConfig(nil, func(string) string { return "" })
		if err != nil {
			t.Fatalf("ParseConfig failed: %v", err)
		}
		if cfg.Port != "8080" || cfg.AgyBin != preferredAgyPath || cfg.PollInterval != 5*time.Minute || cfg.CacheTTL != 15*time.Minute || cfg.CmdTimeout != 30*time.Second {
			t.Errorf("unexpected default config: %+v", cfg)
		}
	})

	t.Run("fallback to agy on PATH when preferred not executable", func(t *testing.T) {
		isExecutableFile = func(string) bool { return false }
		cfg, err := ParseConfig(nil, func(string) string { return "" })
		if err != nil {
			t.Fatalf("ParseConfig failed: %v", err)
		}
		if cfg.AgyBin != "agy" {
			t.Errorf("AgyBin = %q, want %q", cfg.AgyBin, "agy")
		}
	})

	t.Run("help and version flags succeed without reading env", func(t *testing.T) {
		for _, flagArg := range []string{"-h", "--help"} {
			cfg, err := ParseConfig([]string{flagArg}, nil)
			if err != nil || !cfg.ShowHelp {
				t.Fatalf("ParseConfig(%q) = (%+v, %v), want ShowHelp=true", flagArg, cfg, err)
			}
		}
		var helpBuf bytes.Buffer
		PrintUsage(&helpBuf)
		if !strings.Contains(helpBuf.String(), "--cache-ttl") {
			t.Errorf("PrintUsage missing --cache-ttl: %q", helpBuf.String())
		}

		vCfg, err := ParseConfig([]string{"--version"}, nil)
		if err != nil || !vCfg.ShowVersion {
			t.Fatalf("ParseConfig(--version) = (%+v, %v), want ShowVersion=true", vCfg, err)
		}
	})

	t.Run("flags override env and equal cache-ttl == poll-interval allowed", func(t *testing.T) {
		env := map[string]string{
			"AGY_USAGE_PORT":          "9000",
			"AGY_USAGE_BIN":           "/env/agy",
			"AGY_USAGE_POLL_INTERVAL": "2m",
			"AGY_USAGE_CACHE_TTL":     "6m",
			"AGY_USAGE_CMD_TIMEOUT":   "10s",
		}
		getenv := func(k string) string { return env[k] }
		cfg, err := ParseConfig([]string{
			"--port", "9091",
			"--agy-bin", "/flag/agy",
			"--poll-interval", "4m",
			"--cache-ttl", "4m",
			"--cmd-timeout", "5s",
		}, getenv)
		if err != nil {
			t.Fatalf("ParseConfig failed: %v", err)
		}
		if cfg.Port != "9091" || cfg.AgyBin != "/flag/agy" || cfg.PollInterval != 4*time.Minute || cfg.CacheTTL != 4*time.Minute || cfg.CmdTimeout != 5*time.Second {
			t.Errorf("flags did not override env: %+v", cfg)
		}
	})

	t.Run("readDotEnv allowlists keys, enforces regular file and size cap, and preserves env precedence", func(t *testing.T) {
		dir := t.TempDir()
		if m, err := readDotEnv(filepath.Join(dir, "missing.env")); err != nil || m != nil {
			t.Fatalf("missing .env = (%v, %v), want (nil, nil)", m, err)
		}

		envDir := filepath.Join(dir, "dir.env")
		if err := os.Mkdir(envDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := readDotEnv(envDir); err == nil {
			t.Fatal("expected error when .env is a directory")
		}

		envFile := filepath.Join(dir, ".env")
		content := "# comment\nexport AGY_USAGE_PORT=8181\nAGY_USAGE_POLL_INTERVAL=\"3m\"\nAGY_USAGE_CACHE_TTL='9m'\nPORT=9999\nPATH=/evil/bin\nLD_PRELOAD=/evil.so\n"
		if err := os.WriteFile(envFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		symEnv := filepath.Join(dir, "sym.env")
		if err := os.Symlink(envFile, symEnv); err == nil {
			if _, err := readDotEnv(symEnv); err == nil {
				t.Fatal("expected error when .env is a symlink")
			}
		}

		oversized := filepath.Join(dir, "big.env")
		if err := os.WriteFile(oversized, bytes.Repeat([]byte("A"), maxDotEnvBytes+1), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readDotEnv(oversized); err == nil {
			t.Fatal("expected error when .env exceeds 64 KiB")
		}

		dotEnv, err := readDotEnv(envFile)
		if err != nil {
			t.Fatalf("readDotEnv failed: %v", err)
		}
		if _, exists := dotEnv["PORT"]; exists {
			t.Fatal("readDotEnv accepted unprefixed key PORT")
		}
		if _, exists := dotEnv["PATH"]; exists {
			t.Fatal("readDotEnv accepted non-allowlisted key PATH")
		}
		if _, exists := dotEnv["LD_PRELOAD"]; exists {
			t.Fatal("readDotEnv accepted non-allowlisted key LD_PRELOAD")
		}

		lookup := func(k string) (string, bool) {
			if k == "AGY_USAGE_PORT" {
				return "8282", true
			}
			return "", false
		}
		getenv := envWithDotEnv(lookup, dotEnv)
		if got := getenv("AGY_USAGE_PORT"); got != "8282" {
			t.Errorf("AGY_USAGE_PORT = %q, want %q", got, "8282")
		}
		if got := getenv("AGY_USAGE_POLL_INTERVAL"); got != "3m" {
			t.Errorf("AGY_USAGE_POLL_INTERVAL = %q, want %q", got, "3m")
		}
		if got := getenv("AGY_USAGE_CACHE_TTL"); got != "9m" {
			t.Errorf("AGY_USAGE_CACHE_TTL = %q, want %q", got, "9m")
		}
	})

	t.Run("invalid values fail closed", func(t *testing.T) {
		badCases := [][]string{
			{"--port", "0"},
			{"--port", "-1"},
			{"--port", "65536"},
			{"--port", "abc"},
			{"--port", ""},
			{"--agy-bin", ""},
			{"--agy-bin", "bad\x00path"},
			{"--poll-interval", "0s"},
			{"--cache-ttl", "-5m"},
			{"--poll-interval", "5m", "--cache-ttl", "4m"},
			{"--cmd-timeout", "bad"},
			{"--upgrade"},
			{"unexpected-arg"},
		}
		for _, args := range badCases {
			if _, err := ParseConfig(args, func(string) string { return "" }); err == nil {
				t.Errorf("expected error for args %v, got nil", args)
			}
		}
	})
}

type fakeFetcher struct {
	calls atomic.Int32
	snap  QuotaSnapshot
	err   error
}

func (f *fakeFetcher) FetchUsage(_ context.Context) (QuotaSnapshot, error) {
	f.calls.Add(1)
	if f.err != nil {
		return QuotaSnapshot{}, f.err
	}
	return f.snap, nil
}

func TestUsageCacheRetentionTTLExpiryAndConcurrency(t *testing.T) {
	baseNow := time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)
	currentNow := baseNow

	snap, err := ParseUsageJSON([]byte(realAgySampleJSON))
	if err != nil {
		t.Fatal(err)
	}
	fetcher := &fakeFetcher{snap: snap}
	cache := NewUsageCache(fetcher, 15*time.Minute)
	cache.now = func() time.Time { return currentNow }

	// 1. Before first successful poll -> error status and "--"
	before := cache.Response()
	if before.Status != "error" || before.Gemini5hReset != "--" || before.Gemini5hSummary != "--" || before.UpdatedAt != "" {
		t.Fatalf("before first poll = %+v", before)
	}

	// 2. First poll succeeds
	cache.PollOnce(context.Background())
	okResp := cache.Response()
	if okResp.Status != "ok" || okResp.Gemini5hPercent != 89 || okResp.Gemini5hReset != "4h 34m" || okResp.Gemini5hSummary != "89% (4h 34m)" {
		t.Fatalf("after first poll = %+v", okResp)
	}
	if okResp.ThirdParty5hPercent != 100 || okResp.ThirdParty5hReset != "--" || okResp.ThirdParty5hSummary != "100%" {
		t.Fatalf("3p empty reset formatting = %+v", okResp)
	}

	// 3. Subsequent poll fails, still within CACHE_TTL -> snapshot retained, countdown updates dynamically
	currentNow = baseNow.Add(10 * time.Minute)
	fetcher.err = errors.New("agy temporary failure")
	cache.PollOnce(context.Background())

	retained := cache.Response()
	if retained.Status != "ok" || retained.Gemini5hReset != "4h 24m" || retained.Gemini5hSummary != "89% (4h 24m)" {
		t.Fatalf("retained snapshot = %+v", retained)
	}

	// 4. Advance past CACHE_TTL -> error status and "--" resets/summaries
	currentNow = baseNow.Add(15*time.Minute + time.Second)
	expired := cache.Response()
	if expired.Status != "error" || expired.Gemini5hPercent != 0 || expired.Gemini5hReset != "--" || expired.Gemini5hSummary != "--" {
		t.Fatalf("expired response = %+v", expired)
	}
	if expired.UpdatedAt != baseNow.Format(time.RFC3339) {
		t.Errorf("expired UpdatedAt = %q, want %q", expired.UpdatedAt, baseNow.Format(time.RFC3339))
	}

	// 5. Concurrent PollOnce + Response safety
	concCache := NewUsageCache(&fakeFetcher{snap: snap}, 5*time.Minute)
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 50 {
				if id%2 == 0 {
					concCache.PollOnce(context.Background())
				} else {
					_ = concCache.Response()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestHTTPHandlersStatusCodesHeadersAndNoExec(t *testing.T) {
	baseNow := time.Date(2026, 12, 26, 6, 13, 0, 0, time.UTC)
	snap, err := ParseUsageJSON([]byte(realAgySampleJSON))
	if err != nil {
		t.Fatal(err)
	}
	fetcher := &fakeFetcher{snap: snap}
	cache := NewUsageCache(fetcher, 15*time.Minute)
	cache.now = func() time.Time { return baseNow }
	handler := newHandler(cache)

	// 1. Before initial poll -> GET /usage returns HTTP 503 Service Unavailable
	recErr := httptest.NewRecorder()
	handler.ServeHTTP(recErr, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if recErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("uninitialized /usage status = %d, want %d", recErr.Code, http.StatusServiceUnavailable)
	}
	if got := recErr.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	// 2. Populate cache -> GET /usage returns HTTP 200 OK without executing fetcher in handler
	cache.PollOnce(context.Background())
	if got := fetcher.calls.Load(); got != 1 {
		t.Fatalf("expected 1 poll call, got %d", got)
	}

	recH := httptest.NewRecorder()
	handler.ServeHTTP(recH, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recH.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d", recH.Code)
	}
	var hResp healthResponse
	if err := json.Unmarshal(recH.Body.Bytes(), &hResp); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if hResp.Status != "ok" || hResp.Version != version || hResp.Commit != commit {
		t.Errorf("/healthz = %+v", hResp)
	}

	recU := httptest.NewRecorder()
	handler.ServeHTTP(recU, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if recU.Code != http.StatusOK {
		t.Fatalf("/usage status = %d", recU.Code)
	}
	var uResp UsageResponse
	if err := json.Unmarshal(recU.Body.Bytes(), &uResp); err != nil {
		t.Fatalf("decode /usage: %v", err)
	}
	if uResp.Status != "ok" || uResp.Gemini5hSummary != "89% (2h 21m)" {
		t.Errorf("/usage = %+v", uResp)
	}

	// 3. POST /usage -> HTTP 405
	recPost := httptest.NewRecorder()
	handler.ServeHTTP(recPost, httptest.NewRequest(http.MethodPost, "/usage", nil))
	if recPost.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /usage status = %d, want 405", recPost.Code)
	}

	if got := fetcher.calls.Load(); got != 1 {
		t.Fatalf("HTTP handler executed fetcher: calls=%d, want 1", got)
	}
}

func TestAgyRunnerBoundedOutputAndErrors(t *testing.T) {
	dir := t.TempDir()

	// 1. Oversized stdout
	stdoutScript := filepath.Join(dir, "huge-stdout.sh")
	if err := os.WriteFile(stdoutScript, []byte("#!/bin/sh\ndd if=/dev/zero bs=1024 count=2048 2>/dev/null | tr '\\0' 'x'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := NewAgyRunner(stdoutScript, 5*time.Second)
	runner.maxBytes = 1024
	if _, err := runner.FetchUsage(context.Background()); err == nil || !strings.Contains(err.Error(), "exceeded limit") {
		t.Fatalf("expected stdout limit error, got: %v", err)
	}

	// 2. Oversized stderr
	stderrScript := filepath.Join(dir, "huge-stderr.sh")
	if err := os.WriteFile(stderrScript, []byte("#!/bin/sh\ndd if=/dev/zero bs=1024 count=2048 2>/dev/null | tr '\\0' 'e' >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runnerStderr := NewAgyRunner(stderrScript, 5*time.Second)
	runnerStderr.maxBytes = 1024
	if _, err := runnerStderr.FetchUsage(context.Background()); err == nil || !strings.Contains(err.Error(), "exceeded limit") {
		t.Fatalf("expected stderr limit error, got: %v", err)
	}

	// 3. Command timeout
	slowScript := filepath.Join(dir, "slow-agy.sh")
	if err := os.WriteFile(slowScript, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runnerTimeout := NewAgyRunner(slowScript, 100*time.Millisecond)
	if _, err := runnerTimeout.FetchUsage(context.Background()); err == nil {
		t.Fatal("expected timeout error")
	}
}

func FuzzParseUsageJSON(f *testing.F) {
	f.Add([]byte(realAgySampleJSON))
	f.Add([]byte(`{"status":"ERROR"}`))
	f.Add([]byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"buckets":[{"id":"gemini-5h","remaining_fraction":0.5}]}]}}}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(""))

	f.Fuzz(func(t *testing.T, data []byte) {
		snap, err := ParseUsageJSON(data)
		if err != nil {
			return
		}
		if !snap.Gemini5h.Present && !snap.GeminiWeekly.Present && !snap.ThirdParty5h.Present && !snap.ThirdPartyWeekly.Present {
			t.Fatalf("ParseUsageJSON succeeded with zero present buckets")
		}
		for _, b := range []BucketSnapshot{snap.Gemini5h, snap.GeminiWeekly, snap.ThirdParty5h, snap.ThirdPartyWeekly} {
			if b.Percent < 0 || b.Percent > 100 {
				t.Fatalf("percent out of range [0,100]: %d", b.Percent)
			}
		}
	})
}

func FuzzParseConfig(f *testing.F) {
	f.Add("8080", "/root/.local/bin/agy", "5m", "15m", "30s", "--port=8081")
	f.Add("0", "", "0s", "-1m", "bad", "--version")
	f.Add("65535", "agy", "5m", "4m", "1s", "--help")
	f.Add("99999", "a\x00b", "5m", "15m", "30s", "--unknown")

	f.Fuzz(func(t *testing.T, port, agyBin, poll, ttl, timeout, extraArg string) {
		env := map[string]string{
			"AGY_USAGE_PORT":          port,
			"AGY_USAGE_BIN":           agyBin,
			"AGY_USAGE_POLL_INTERVAL": poll,
			"AGY_USAGE_CACHE_TTL":     ttl,
			"AGY_USAGE_CMD_TIMEOUT":   timeout,
		}
		var args []string
		if extraArg != "" {
			args = strings.Fields(extraArg)
		}
		cfg, err := ParseConfig(args, func(k string) string { return env[k] })
		if err != nil || cfg.ShowVersion || cfg.ShowHelp {
			return
		}
		p, perr := strconv.Atoi(cfg.Port)
		if perr != nil || p < 1 || p > 65535 {
			t.Fatalf("invalid accepted port: %q", cfg.Port)
		}
		if cfg.PollInterval <= 0 || cfg.CacheTTL < cfg.PollInterval || cfg.CmdTimeout <= 0 || cfg.AgyBin == "" || strings.ContainsRune(cfg.AgyBin, '\x00') {
			t.Fatalf("invalid accepted config: %+v", cfg)
		}
	})
}
