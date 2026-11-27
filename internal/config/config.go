// Package config loads and validates runtime configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config holds the runtime configuration for iptv-proxy.
type Config struct {
	StreamAddr        string        // IPTVP_STREAM_ADDR, default ":8095"
	AdminAddr         string        // IPTVP_ADMIN_ADDR, default "127.0.0.1:8096"
	MetricsAddr       string        // IPTVP_METRICS_ADDR, default ":9095"
	DataDir           string        // IPTVP_DATA_DIR, default "./data"
	DBPath            string        // IPTVP_DB, default DataDir+"/iptv.db"
	VODCacheDir       string        // IPTVP_VOD_CACHE_DIR, default DataDir+"/vod"
	VODCacheMaxGB     int           // IPTVP_VOD_CACHE_GB, default 200
	VODCompleteAfter  time.Duration // IPTVP_VOD_COMPLETE_AFTER, default 10m
	VODPrefetchTTL    time.Duration // IPTVP_VOD_PREFETCH_TTL, default 72h (0 = no expiry)
	LiveDelay         time.Duration // IPTVP_LIVE_DELAY, default 10s
	LiveBuffer        time.Duration // IPTVP_LIVE_BUFFER, default 60s (must be > LiveDelay)
	LiveLinger        time.Duration // IPTVP_LIVE_LINGER, default 15s
	SyncInterval      time.Duration // IPTVP_SYNC_INTERVAL, default 6h
	EPGInterval       time.Duration // IPTVP_EPG_INTERVAL, default 12h
	AdminUser         string        // IPTVP_ADMIN_USER, default "admin"
	AdminPassword     string        // IPTVP_ADMIN_PASSWORD, required (error if empty)
	BootstrapListURL  string        // IPTVP_BOOTSTRAP_LIST_URL, optional get.php or Xtream base URL
	BootstrapProfiles string        // IPTVP_BOOTSTRAP_PROFILES, optional comma-separated name:username:password
	PublicURL         string        // IPTVP_PUBLIC_URL, optional: how the TVs reach the stream listener, e.g. http://192.168.1.10:8095
	PlayerURL         string        // IPTVP_PLAYER_URL, optional: override URL for the "Guarda" link in the admin panel (default "/watch")
	LogFormat         string        // IPTVP_LOG_FORMAT: "text" | "json", default "text"
	LogLevel          slog.Level    // IPTVP_LOG_LEVEL: debug|info|warn|error, default info
}

// Load reads configuration from the environment via getenv.
// If getenv is nil, os.Getenv is used.
func Load(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}

	cfg := Config{
		StreamAddr:       ":8095",
		AdminAddr:        "127.0.0.1:8096",
		MetricsAddr:      ":9095",
		DataDir:          "./data",
		VODCacheMaxGB:    200,
		VODCompleteAfter: 10 * time.Minute,
		VODPrefetchTTL:   72 * time.Hour,
		LiveDelay:        10 * time.Second,
		LiveBuffer:       60 * time.Second,
		LiveLinger:       15 * time.Second,
		SyncInterval:     6 * time.Hour,
		EPGInterval:      12 * time.Hour,
		AdminUser:        "admin",
		LogFormat:        "text",
		LogLevel:         slog.LevelInfo,
	}

	if v := strings.TrimSpace(getenv("IPTVP_STREAM_ADDR")); v != "" {
		cfg.StreamAddr = v
	}
	if v := strings.TrimSpace(getenv("IPTVP_ADMIN_ADDR")); v != "" {
		cfg.AdminAddr = v
	}
	if v := strings.TrimSpace(getenv("IPTVP_METRICS_ADDR")); v != "" {
		cfg.MetricsAddr = v
	}
	if v := strings.TrimSpace(getenv("IPTVP_DATA_DIR")); v != "" {
		cfg.DataDir = v
	}

	cfg.DBPath = filepath.Join(cfg.DataDir, "iptv.db")
	if v := strings.TrimSpace(getenv("IPTVP_DB")); v != "" {
		cfg.DBPath = v
	}

	cfg.VODCacheDir = filepath.Join(cfg.DataDir, "vod")
	if v := strings.TrimSpace(getenv("IPTVP_VOD_CACHE_DIR")); v != "" {
		cfg.VODCacheDir = v
	}

	var err error
	if cfg.VODCacheMaxGB, err = parseInt(getenv, "IPTVP_VOD_CACHE_GB", cfg.VODCacheMaxGB); err != nil {
		return Config{}, err
	}
	if cfg.VODCacheMaxGB < 0 {
		return Config{}, fmt.Errorf("IPTVP_VOD_CACHE_GB must be non-negative, got %d", cfg.VODCacheMaxGB)
	}

	if cfg.VODCompleteAfter, err = parseDuration(getenv, "IPTVP_VOD_COMPLETE_AFTER", cfg.VODCompleteAfter); err != nil {
		return Config{}, err
	}
	if cfg.VODCompleteAfter < 0 {
		return Config{}, fmt.Errorf("IPTVP_VOD_COMPLETE_AFTER must be non-negative, got %s", cfg.VODCompleteAfter)
	}

	if cfg.VODPrefetchTTL, err = parseDuration(getenv, "IPTVP_VOD_PREFETCH_TTL", cfg.VODPrefetchTTL); err != nil {
		return Config{}, err
	}
	if cfg.VODPrefetchTTL < 0 {
		return Config{}, fmt.Errorf("IPTVP_VOD_PREFETCH_TTL must be non-negative, got %s", cfg.VODPrefetchTTL)
	}

	if cfg.LiveDelay, err = parseDuration(getenv, "IPTVP_LIVE_DELAY", cfg.LiveDelay); err != nil {
		return Config{}, err
	}
	if cfg.LiveDelay < 0 {
		return Config{}, fmt.Errorf("IPTVP_LIVE_DELAY must be non-negative, got %s", cfg.LiveDelay)
	}

	if cfg.LiveBuffer, err = parseDuration(getenv, "IPTVP_LIVE_BUFFER", cfg.LiveBuffer); err != nil {
		return Config{}, err
	}
	if cfg.LiveBuffer <= cfg.LiveDelay {
		return Config{}, fmt.Errorf("IPTVP_LIVE_BUFFER (%s) must be greater than IPTVP_LIVE_DELAY (%s)", cfg.LiveBuffer, cfg.LiveDelay)
	}

	if cfg.LiveLinger, err = parseDuration(getenv, "IPTVP_LIVE_LINGER", cfg.LiveLinger); err != nil {
		return Config{}, err
	}
	if cfg.LiveLinger < 0 {
		return Config{}, fmt.Errorf("IPTVP_LIVE_LINGER must be non-negative, got %s", cfg.LiveLinger)
	}

	if cfg.SyncInterval, err = parseDuration(getenv, "IPTVP_SYNC_INTERVAL", cfg.SyncInterval); err != nil {
		return Config{}, err
	}
	if cfg.SyncInterval <= 0 {
		return Config{}, fmt.Errorf("IPTVP_SYNC_INTERVAL must be positive, got %s", cfg.SyncInterval)
	}

	if cfg.EPGInterval, err = parseDuration(getenv, "IPTVP_EPG_INTERVAL", cfg.EPGInterval); err != nil {
		return Config{}, err
	}
	if cfg.EPGInterval <= 0 {
		return Config{}, fmt.Errorf("IPTVP_EPG_INTERVAL must be positive, got %s", cfg.EPGInterval)
	}

	if v := strings.TrimSpace(getenv("IPTVP_ADMIN_USER")); v != "" {
		cfg.AdminUser = v
	}

	cfg.AdminPassword = getenv("IPTVP_ADMIN_PASSWORD")
	if cfg.AdminPassword == "" {
		return Config{}, errors.New("IPTVP_ADMIN_PASSWORD is required")
	}

	if v := strings.TrimSpace(getenv("IPTVP_BOOTSTRAP_LIST_URL")); v != "" {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("IPTVP_BOOTSTRAP_LIST_URL must be a valid http or https URL")
		}
		cfg.BootstrapListURL = v
	}

	cfg.BootstrapProfiles = strings.TrimSpace(getenv("IPTVP_BOOTSTRAP_PROFILES"))

	if v := strings.TrimRight(strings.TrimSpace(getenv("IPTVP_PUBLIC_URL")), "/"); v != "" {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("IPTVP_PUBLIC_URL must be a valid http or https URL")
		}
		cfg.PublicURL = v
	}

	if v := strings.TrimSpace(getenv("IPTVP_PLAYER_URL")); v != "" {
		if strings.HasPrefix(v, "/") {
			cfg.PlayerURL = v
		} else {
			u, err := url.Parse(v)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return Config{}, fmt.Errorf("IPTVP_PLAYER_URL must be a relative path or a valid http/https URL")
			}
			cfg.PlayerURL = strings.TrimRight(v, "/")
		}
	}

	if v := strings.TrimSpace(getenv("IPTVP_LOG_FORMAT")); v != "" {
		switch strings.ToLower(v) {
		case "text", "json":
			cfg.LogFormat = strings.ToLower(v)
		default:
			return Config{}, fmt.Errorf("IPTVP_LOG_FORMAT must be \"text\" or \"json\", got %q", v)
		}
	}

	if v := strings.TrimSpace(getenv("IPTVP_LOG_LEVEL")); v != "" {
		lvl, err := parseLogLevel(v)
		if err != nil {
			return Config{}, err
		}
		cfg.LogLevel = lvl
	}

	return cfg, nil
}

func parseInt(getenv func(string) string, key string, def int) (int, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", key, v, err)
	}
	return n, nil
}

func parseDuration(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", key, v, err)
	}
	return d, nil
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(raw) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid IPTVP_LOG_LEVEL %q: must be debug, info, warn, or error", raw)
	}
}
