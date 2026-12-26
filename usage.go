package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	maxAgyOutputBytes = 1 << 20 // 1 MiB per stream (stdout and stderr)
	unavailableText   = "--"
)

// BucketSnapshot holds parsed quota data for a single agy bucket.
type BucketSnapshot struct {
	Present bool
	Percent int
	ResetAt time.Time
}

// QuotaSnapshot holds parsed quota values for all tracked buckets.
type QuotaSnapshot struct {
	Gemini5h         BucketSnapshot
	GeminiWeekly     BucketSnapshot
	ThirdParty5h     BucketSnapshot
	ThirdPartyWeekly BucketSnapshot
}

// UsageResponse is the flat JSON payload returned by GET /usage.
type UsageResponse struct {
	Gemini5hPercent         int    `json:"gemini_5h_percent"`
	Gemini5hReset           string `json:"gemini_5h_reset"`
	Gemini5hResetAt         string `json:"gemini_5h_reset_at"`
	Gemini5hSummary         string `json:"gemini_5h_summary"`
	GeminiWeeklyPercent     int    `json:"gemini_weekly_percent"`
	GeminiWeeklyReset       string `json:"gemini_weekly_reset"`
	GeminiWeeklyResetAt     string `json:"gemini_weekly_reset_at"`
	GeminiWeeklySummary     string `json:"gemini_weekly_summary"`
	ThirdParty5hPercent     int    `json:"third_party_5h_percent"`
	ThirdParty5hReset       string `json:"third_party_5h_reset"`
	ThirdParty5hResetAt     string `json:"third_party_5h_reset_at"`
	ThirdParty5hSummary     string `json:"third_party_5h_summary"`
	ThirdPartyWeeklyPercent int    `json:"third_party_weekly_percent"`
	ThirdPartyWeeklyReset   string `json:"third_party_weekly_reset"`
	ThirdPartyWeeklyResetAt string `json:"third_party_weekly_reset_at"`
	ThirdPartyWeeklySummary string `json:"third_party_weekly_summary"`
	Status                  string `json:"status"`
	UpdatedAt               string `json:"updated_at"`
}

type agyUsagePayload struct {
	Status  string `json:"status"`
	Command struct {
		Data struct {
			Groups []struct {
				Buckets []struct {
					ID                string   `json:"id"`
					RemainingFraction *float64 `json:"remaining_fraction"`
					ResetTime         string   `json:"reset_time"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

// ParseUsageJSON parses the JSON output of `agy usage --json`.
func ParseUsageJSON(data []byte) (QuotaSnapshot, error) {
	if int64(len(data)) > maxAgyOutputBytes {
		return QuotaSnapshot{}, fmt.Errorf("usage payload exceeds %d bytes", maxAgyOutputBytes)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return QuotaSnapshot{}, errors.New("empty usage payload")
	}

	var payload agyUsagePayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return QuotaSnapshot{}, fmt.Errorf("decode usage json: %w", err)
	}
	if payload.Status != "SUCCESS" {
		return QuotaSnapshot{}, fmt.Errorf("agy usage status is %q, expected SUCCESS", payload.Status)
	}

	var snap QuotaSnapshot
	matched := 0

	for _, group := range payload.Command.Data.Groups {
		for _, b := range group.Buckets {
			var target *BucketSnapshot
			switch b.ID {
			case "gemini-5h":
				target = &snap.Gemini5h
			case "gemini-weekly":
				target = &snap.GeminiWeekly
			case "3p-5h":
				target = &snap.ThirdParty5h
			case "3p-weekly":
				target = &snap.ThirdPartyWeekly
			default:
				continue
			}

			if b.RemainingFraction == nil {
				return QuotaSnapshot{}, fmt.Errorf("bucket %q missing remaining_fraction", b.ID)
			}
			pct := fractionToPercent(*b.RemainingFraction)

			var resetAt time.Time
			if rawReset := strings.TrimSpace(b.ResetTime); rawReset != "" {
				parsed, err := time.Parse(time.RFC3339Nano, rawReset)
				if err != nil {
					return QuotaSnapshot{}, fmt.Errorf("bucket %q invalid reset_time %q: %w", b.ID, rawReset, err)
				}
				resetAt = parsed.UTC()
			}

			*target = BucketSnapshot{
				Present: true,
				Percent: pct,
				ResetAt: resetAt,
			}
			matched++
		}
	}

	if matched == 0 {
		return QuotaSnapshot{}, errors.New("no recognized quota buckets found in usage payload")
	}
	return snap, nil
}

func fractionToPercent(f float64) int {
	if math.IsNaN(f) {
		return 0
	}
	if math.IsInf(f, 1) {
		return 100
	}
	if math.IsInf(f, -1) {
		return 0
	}
	pct := int(math.Round(f * 100))
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// FormatCountdown formats the remaining duration until resetAt relative to now.
func FormatCountdown(resetAt, now time.Time) string {
	if resetAt.IsZero() {
		return unavailableText
	}
	d := resetAt.Sub(now)
	if d <= 0 {
		return "Now"
	}
	if d >= 24*time.Hour {
		days := int(d / (24 * time.Hour))
		hours := int((d % (24 * time.Hour)) / time.Hour)
		if hours == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd %dh", days, hours)
	}
	if d >= time.Hour {
		hours := int(d / time.Hour)
		mins := int((d % time.Hour) / time.Minute)
		if mins == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh %dm", hours, mins)
	}
	mins := int(d / time.Minute)
	if mins == 0 {
		return "<1m"
	}
	return fmt.Sprintf("%dm", mins)
}

// FormatSummary formats a bucket's percentage and countdown for Homepage list widgets.
func FormatSummary(b BucketSnapshot, now time.Time) string {
	if !b.Present {
		return unavailableText
	}
	if b.ResetAt.IsZero() {
		return fmt.Sprintf("%d%%", b.Percent)
	}
	return fmt.Sprintf("%d%% (%s)", b.Percent, FormatCountdown(b.ResetAt, now))
}

func formatBucketFields(b BucketSnapshot, now time.Time) (pct int, reset, resetAt, summary string) {
	if !b.Present {
		return 0, unavailableText, "", unavailableText
	}
	reset = FormatCountdown(b.ResetAt, now)
	if !b.ResetAt.IsZero() {
		resetAt = b.ResetAt.UTC().Format(time.RFC3339)
	}
	summary = FormatSummary(b, now)
	return b.Percent, reset, resetAt, summary
}

func errorUsageResponse(updatedAt string) UsageResponse {
	return UsageResponse{
		Gemini5hReset:           unavailableText,
		Gemini5hSummary:         unavailableText,
		GeminiWeeklyReset:       unavailableText,
		GeminiWeeklySummary:     unavailableText,
		ThirdParty5hReset:       unavailableText,
		ThirdParty5hSummary:     unavailableText,
		ThirdPartyWeeklyReset:   unavailableText,
		ThirdPartyWeeklySummary: unavailableText,
		Status:                  "error",
		UpdatedAt:               updatedAt,
	}
}

// UsageFetcher retrieves raw usage snapshots from agy.
type UsageFetcher interface {
	FetchUsage(ctx context.Context) (QuotaSnapshot, error)
}

// AgyRunner executes `<agy-bin> usage --json` with bounded output capture.
type AgyRunner struct {
	bin      string
	timeout  time.Duration
	maxBytes int64
}

// NewAgyRunner constructs a runner for the given agy binary and command timeout.
func NewAgyRunner(bin string, timeout time.Duration) *AgyRunner {
	return &AgyRunner{
		bin:      bin,
		timeout:  timeout,
		maxBytes: maxAgyOutputBytes,
	}
}

// FetchUsage runs `<bin> usage --json`, captures bounded stdout and stderr separately,
// and parses the resulting JSON payload.
func (r *AgyRunner) FetchUsage(ctx context.Context) (QuotaSnapshot, error) {
	runCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, r.bin, "usage", "--json") // #nosec G204 -- operator-configured agy binary with fixed arguments

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return QuotaSnapshot{}, fmt.Errorf("create stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return QuotaSnapshot{}, fmt.Errorf("create stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return QuotaSnapshot{}, fmt.Errorf("start agy command: %w", err)
	}

	var (
		stdoutData []byte
		stdoutErr  error
		stderrData []byte
		stderrErr  error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		stdoutData, stdoutErr = readBoundedStream(stdoutPipe, r.maxBytes, cancel)
	}()
	go func() {
		defer wg.Done()
		stderrData, stderrErr = readBoundedStream(stderrPipe, r.maxBytes, cancel)
	}()

	wg.Wait()
	waitErr := cmd.Wait()

	if stdoutErr != nil {
		return QuotaSnapshot{}, fmt.Errorf("read agy stdout: %w", stdoutErr)
	}
	if stderrErr != nil {
		return QuotaSnapshot{}, fmt.Errorf("read agy stderr: %w", stderrErr)
	}
	if waitErr != nil {
		return QuotaSnapshot{}, fmt.Errorf("agy command failed: %w (stderr bytes: %d)", waitErr, len(stderrData))
	}

	return ParseUsageJSON(stdoutData)
}

var errOutputLimitExceeded = errors.New("output exceeded limit")

func readBoundedStream(r io.Reader, limit int64, onOverflow func()) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		if onOverflow != nil {
			onOverflow()
		}
		_, _ = io.Copy(io.Discard, r)
		return data[:limit], fmt.Errorf("%w (%d bytes)", errOutputLimitExceeded, limit)
	}
	return data, nil
}

// UsageCache stores the last successful QuotaSnapshot and formats responses on read.
type UsageCache struct {
	fetcher UsageFetcher
	ttl     time.Duration
	now     func() time.Time

	mu          sync.RWMutex
	snapshot    QuotaSnapshot
	hasSnapshot bool
	lastSuccess time.Time
}

// NewUsageCache initializes an empty UsageCache with the given TTL.
func NewUsageCache(fetcher UsageFetcher, ttl time.Duration) *UsageCache {
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	return &UsageCache{
		fetcher: fetcher,
		ttl:     ttl,
		now:     time.Now,
	}
}

// PollOnce runs one background poll and updates the cached snapshot on success.
// On failure, the last valid snapshot is retained until CacheTTL expires.
func (c *UsageCache) PollOnce(ctx context.Context) {
	snap, err := c.fetcher.FetchUsage(ctx)
	if err != nil {
		log.Printf("poll error: %v", err)
		return
	}

	now := c.now().UTC()
	c.mu.Lock()
	c.snapshot = snap
	c.hasSnapshot = true
	c.lastSuccess = now
	c.mu.Unlock()
}

// RunTicker polls every interval until ctx is canceled.
func (c *UsageCache) RunTicker(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.PollOnce(ctx)
		}
	}
}

// StartPolling runs an immediate poll and repeats on interval until ctx is canceled.
func (c *UsageCache) StartPolling(ctx context.Context, interval time.Duration) {
	c.PollOnce(ctx)
	c.RunTicker(ctx, interval)
}

// Response builds a UsageResponse from the cached snapshot against current wall time.
// It never executes agy.
func (c *UsageCache) Response() UsageResponse {
	now := c.now().UTC()

	c.mu.RLock()
	hasSnapshot := c.hasSnapshot
	lastSuccess := c.lastSuccess
	snap := c.snapshot
	c.mu.RUnlock()

	updatedAt := ""
	if hasSnapshot {
		updatedAt = lastSuccess.UTC().Format(time.RFC3339)
	}

	if !hasSnapshot || now.Sub(lastSuccess) > c.ttl {
		return errorUsageResponse(updatedAt)
	}

	resp := UsageResponse{
		Status:    "ok",
		UpdatedAt: updatedAt,
	}
	resp.Gemini5hPercent, resp.Gemini5hReset, resp.Gemini5hResetAt, resp.Gemini5hSummary = formatBucketFields(snap.Gemini5h, now)
	resp.GeminiWeeklyPercent, resp.GeminiWeeklyReset, resp.GeminiWeeklyResetAt, resp.GeminiWeeklySummary = formatBucketFields(snap.GeminiWeekly, now)
	resp.ThirdParty5hPercent, resp.ThirdParty5hReset, resp.ThirdParty5hResetAt, resp.ThirdParty5hSummary = formatBucketFields(snap.ThirdParty5h, now)
	resp.ThirdPartyWeeklyPercent, resp.ThirdPartyWeeklyReset, resp.ThirdPartyWeeklyResetAt, resp.ThirdPartyWeeklySummary = formatBucketFields(snap.ThirdPartyWeekly, now)
	return resp
}
