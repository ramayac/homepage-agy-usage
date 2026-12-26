package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultPort         = "8080"
	defaultPollInterval = 5 * time.Minute
	defaultCacheTTL     = 15 * time.Minute
	defaultCmdTimeout   = 30 * time.Second
	fallbackAgyBin      = "agy"
	preferredAgyPath    = "/root/.local/bin/agy"
	maxDotEnvBytes      = 64 << 10 // 64 KiB
)

var isExecutableFile = checkExecutableFile

// Config holds runtime settings parsed from CLI flags and environment variables.
type Config struct {
	Port         string
	AgyBin       string
	PollInterval time.Duration
	CacheTTL     time.Duration
	CmdTimeout   time.Duration
	ShowVersion  bool
	ShowHelp     bool
}

func checkExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

func defaultAgyBin() string {
	if isExecutableFile(preferredAgyPath) {
		return preferredAgyPath
	}
	return fallbackAgyBin
}

func isAllowedEnvKey(k string) bool {
	switch k {
	case "AGY_USAGE_PORT", "AGY_USAGE_BIN", "AGY_USAGE_POLL_INTERVAL", "AGY_USAGE_CACHE_TTL", "AGY_USAGE_CMD_TIMEOUT":
		return true
	default:
		return false
	}
}

// readDotEnv reads allowlisted KEY=VALUE pairs from a regular .env file capped at 64 KiB.
// Missing files return (nil, nil); non-regular files (directories, FIFOs, symlinks, devices) fail closed.
func readDotEnv(path string) (map[string]string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}

	f, err := os.Open(path) // #nosec G304 -- opens validated regular local .env config file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxDotEnvBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxDotEnvBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, maxDotEnvBytes)
	}

	values := make(map[string]string)
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if !isAllowedEnvKey(k) {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		values[k] = v
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

// envWithDotEnv returns a lookup function where set process env vars take precedence over dotEnv values.
func envWithDotEnv(lookup func(string) (string, bool), dotEnv map[string]string) func(string) string {
	return func(key string) string {
		if lookup != nil {
			if val, ok := lookup(key); ok {
				return val
			}
		}
		return dotEnv[key]
	}
}

// PrintUsage writes CLI help text to w.
func PrintUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage: homepage-agy-usage [flags]

Flags:
  --port string            HTTP listen port, 1-65535 (env: AGY_USAGE_PORT, default "8080")
  --agy-bin string         Path to agy executable (env: AGY_USAGE_BIN, default "/root/.local/bin/agy" or "agy")
  --poll-interval duration Background poll interval (env: AGY_USAGE_POLL_INTERVAL, default 5m)
  --cache-ttl duration     Max snapshot age before HTTP 503 error (>= poll-interval, env: AGY_USAGE_CACHE_TTL, default 15m)
  --cmd-timeout duration   Timeout per agy execution (env: AGY_USAGE_CMD_TIMEOUT, default 30s)
  --version                Print version and exit
  -h, --help               Show this help and exit
`)
}

// ParseConfig parses CLI flags and environment variables into a validated Config.
// Precedence is: CLI flags > environment variables > defaults.
func ParseConfig(args []string, getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}

	fs := flag.NewFlagSet("homepage-agy-usage", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		portFlag    string
		agyBinFlag  string
		pollFlag    string
		ttlFlag     string
		timeoutFlag string
		versionFlag bool
	)

	fs.StringVar(&portFlag, "port", "", "HTTP listen port")
	fs.StringVar(&agyBinFlag, "agy-bin", "", "Path to agy executable")
	fs.StringVar(&pollFlag, "poll-interval", "", "Background poll interval")
	fs.StringVar(&ttlFlag, "cache-ttl", "", "Maximum age of cached snapshot before error")
	fs.StringVar(&timeoutFlag, "cmd-timeout", "", "Timeout for agy command execution")
	fs.BoolVar(&versionFlag, "version", false, "Print version and exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return Config{ShowHelp: true}, nil
		}
		return Config{}, err
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if versionFlag {
		return Config{ShowVersion: true}, nil
	}

	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	resolveValue := func(flagName, flagVal, envKey, fallback string) string {
		if setFlags[flagName] {
			return strings.TrimSpace(flagVal)
		}
		if envVal := strings.TrimSpace(getenv(envKey)); envVal != "" {
			return envVal
		}
		return fallback
	}

	portStr := resolveValue("port", portFlag, "AGY_USAGE_PORT", defaultPort)
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1 || portNum > 65535 {
		return Config{}, fmt.Errorf("invalid AGY_USAGE_PORT %q (must be an integer between 1 and 65535)", portStr)
	}

	var agyBin string
	if setFlags["agy-bin"] {
		agyBin = strings.TrimSpace(agyBinFlag)
		if agyBin == "" {
			return Config{}, errors.New("invalid AGY_USAGE_BIN: must not be empty")
		}
	} else if envBin := strings.TrimSpace(getenv("AGY_USAGE_BIN")); envBin != "" {
		agyBin = envBin
	} else {
		agyBin = defaultAgyBin()
	}
	if strings.ContainsRune(agyBin, '\x00') {
		return Config{}, errors.New("invalid AGY_USAGE_BIN: contains NUL byte")
	}

	pollRaw := resolveValue("poll-interval", pollFlag, "AGY_USAGE_POLL_INTERVAL", defaultPollInterval.String())
	pollInterval, err := parsePositiveDuration("AGY_USAGE_POLL_INTERVAL", pollRaw)
	if err != nil {
		return Config{}, err
	}

	ttlRaw := resolveValue("cache-ttl", ttlFlag, "AGY_USAGE_CACHE_TTL", defaultCacheTTL.String())
	cacheTTL, err := parsePositiveDuration("AGY_USAGE_CACHE_TTL", ttlRaw)
	if err != nil {
		return Config{}, err
	}
	if cacheTTL < pollInterval {
		return Config{}, fmt.Errorf("invalid AGY_USAGE_CACHE_TTL %s (must be greater than or equal to AGY_USAGE_POLL_INTERVAL %s)", cacheTTL, pollInterval)
	}

	timeoutRaw := resolveValue("cmd-timeout", timeoutFlag, "AGY_USAGE_CMD_TIMEOUT", defaultCmdTimeout.String())
	cmdTimeout, err := parsePositiveDuration("AGY_USAGE_CMD_TIMEOUT", timeoutRaw)
	if err != nil {
		return Config{}, err
	}

	return Config{
		Port:         strconv.Itoa(portNum),
		AgyBin:       agyBin,
		PollInterval: pollInterval,
		CacheTTL:     cacheTTL,
		CmdTimeout:   cmdTimeout,
	}, nil
}

func parsePositiveDuration(name, raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	d, err := time.ParseDuration(trimmed)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid %s %q (must be a positive duration such as 5m)", name, raw)
	}
	return d, nil
}
