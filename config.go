package main

import (
	"bufio"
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
)

var (
	preferredAgyPath = "/root/.local/bin/agy"
	isExecutableFile = checkExecutableFile
)

// Config holds runtime settings parsed from flags and environment variables.
type Config struct {
	Port               string
	AgyBin             string
	PollInterval       time.Duration
	CacheTTL           time.Duration
	CmdTimeout         time.Duration
	ShowVersion        bool
	Upgrade            bool
	FromSource         bool
	RequireAttestation bool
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

// loadDotEnv reads KEY=VALUE pairs from path without overriding set env vars.
func loadDotEnv(path string) error {
	f, err := os.Open(path) // #nosec G304 -- loads local .env config file
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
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
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			if _, exists := os.LookupEnv(k); !exists {
				if err := os.Setenv(k, v); err != nil {
					return err
				}
			}
		}
	}
	return sc.Err()
}

// ParseConfig parses CLI flags and environment variables into a validated Config.
// Precedence is: CLI flags > environment variables > defaults.
func ParseConfig(args []string, getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}

	envPort := strings.TrimSpace(getenv("PORT"))
	if envPort == "" {
		envPort = defaultPort
	}
	envAgyBin := strings.TrimSpace(getenv("AGY_BIN"))
	envPoll := strings.TrimSpace(getenv("POLL_INTERVAL"))
	if envPoll == "" {
		envPoll = defaultPollInterval.String()
	}
	envTTL := strings.TrimSpace(getenv("CACHE_TTL"))
	if envTTL == "" {
		envTTL = defaultCacheTTL.String()
	}
	envTimeout := strings.TrimSpace(getenv("CMD_TIMEOUT"))
	if envTimeout == "" {
		envTimeout = defaultCmdTimeout.String()
	}

	fs := flag.NewFlagSet("homepage-agy-usage", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		portFlag               string
		agyBinFlag             string
		pollFlag               string
		ttlFlag                string
		timeoutFlag            string
		versionFlag            bool
		upgradeFlag            bool
		fromSourceFlag         bool
		requireAttestationFlag bool
	)

	fs.StringVar(&portFlag, "port", envPort, "HTTP listen port")
	fs.StringVar(&agyBinFlag, "agy-bin", envAgyBin, "Path to agy executable")
	fs.StringVar(&pollFlag, "poll-interval", envPoll, "Background poll interval")
	fs.StringVar(&ttlFlag, "cache-ttl", envTTL, "Maximum age of cached snapshot before error")
	fs.StringVar(&timeoutFlag, "cmd-timeout", envTimeout, "Timeout for agy command execution")
	fs.BoolVar(&versionFlag, "version", false, "Print version and exit")
	fs.BoolVar(&upgradeFlag, "upgrade", false, "Upgrade binary from GitHub Releases")
	fs.BoolVar(&fromSourceFlag, "from-source", false, "Build from tag with go install during --upgrade")
	fs.BoolVar(&requireAttestationFlag, "require-attestation", false, "Fail --upgrade if provenance attestation is unavailable")

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}

	cfg := Config{
		ShowVersion:        versionFlag,
		Upgrade:            upgradeFlag,
		FromSource:         fromSourceFlag,
		RequireAttestation: requireAttestationFlag,
	}

	if (cfg.FromSource || cfg.RequireAttestation) && !cfg.Upgrade {
		return Config{}, fmt.Errorf("--from-source and --require-attestation require --upgrade")
	}
	if cfg.ShowVersion || cfg.Upgrade {
		return cfg, nil
	}

	portStr := strings.TrimSpace(portFlag)
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1 || portNum > 65535 {
		return Config{}, fmt.Errorf("invalid PORT %q (must be an integer between 1 and 65535)", portStr)
	}
	cfg.Port = strconv.Itoa(portNum)

	agyBin := strings.TrimSpace(agyBinFlag)
	if agyBin == "" {
		agyBin = defaultAgyBin()
	}
	if strings.ContainsRune(agyBin, '\x00') {
		return Config{}, fmt.Errorf("invalid AGY_BIN: contains NUL byte")
	}
	cfg.AgyBin = agyBin

	pollInterval, err := parsePositiveDuration("POLL_INTERVAL", pollFlag)
	if err != nil {
		return Config{}, err
	}
	cfg.PollInterval = pollInterval

	cacheTTL, err := parsePositiveDuration("CACHE_TTL", ttlFlag)
	if err != nil {
		return Config{}, err
	}
	cfg.CacheTTL = cacheTTL

	cmdTimeout, err := parsePositiveDuration("CMD_TIMEOUT", timeoutFlag)
	if err != nil {
		return Config{}, err
	}
	cfg.CmdTimeout = cmdTimeout

	return cfg, nil
}

func parsePositiveDuration(name, raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	d, err := time.ParseDuration(trimmed)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid %s %q (must be a positive duration such as 5m)", name, raw)
	}
	return d, nil
}
