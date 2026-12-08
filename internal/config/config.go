package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultTMDBAPIOrigin     = "https://api.themoviedb.org"
	DefaultTMDBImageOrigin   = "https://image.tmdb.org"
	DefaultTVDBAPIOrigin     = "https://api4.thetvdb.com"
	DefaultTVDBArtworkOrigin = "https://artworks.thetvdb.com"
	DefaultTVDBLegacyOrigin  = "https://www.thetvdb.com"
)

// Config holds runtime configuration loaded from environment variables.
type Config struct {
	Addr string

	TMDBAPIOrigin     *url.URL
	TMDBImageOrigin   *url.URL
	TVDBAPIOrigin     *url.URL
	TVDBArtworkOrigin *url.URL
	TVDBLegacyOrigin  *url.URL

	CacheDir           string
	CacheMemMaxBytes   int64
	CacheDiskMaxBytes  int64
	CacheMaxEntryBytes int64

	APITTL           time.Duration
	APIStaleTTL      time.Duration
	APIShortTTL      time.Duration
	APIShortStaleTTL time.Duration
	ImageTTL         time.Duration
	ImageStaleTTL    time.Duration
	NegativeTTL      time.Duration

	CacheSharePublic           bool
	RewriteTMDBConfigImageHost bool

	UpstreamConnectTimeout  time.Duration
	UpstreamHeaderTimeout   time.Duration
	UpstreamRequestTimeout  time.Duration
	UpstreamMaxRetries      int
	UpstreamRetryDelay      time.Duration
	UpstreamAPIRPS          float64
	UpstreamAPIBurst        int
	BreakerFailureThreshold int
	BreakerResetTimeout     time.Duration

	ShutdownTimeout time.Duration
	LogLevel        slog.Level
}

// Default returns a Config populated with sensible production defaults.
func Default() Config {
	return Config{
		Addr:                       ":3000",
		TMDBAPIOrigin:              mustParseURL(DefaultTMDBAPIOrigin),
		TMDBImageOrigin:            mustParseURL(DefaultTMDBImageOrigin),
		TVDBAPIOrigin:              mustParseURL(DefaultTVDBAPIOrigin),
		TVDBArtworkOrigin:          mustParseURL(DefaultTVDBArtworkOrigin),
		TVDBLegacyOrigin:           mustParseURL(DefaultTVDBLegacyOrigin),
		CacheDir:                   "/data/cache",
		CacheMemMaxBytes:           256 * 1024 * 1024,
		CacheDiskMaxBytes:          10 * 1024 * 1024 * 1024,
		CacheMaxEntryBytes:         32 * 1024 * 1024,
		APITTL:                     72 * time.Hour,
		APIStaleTTL:                168 * time.Hour,
		APIShortTTL:                30 * time.Minute,
		APIShortStaleTTL:           2 * time.Hour,
		ImageTTL:                   720 * time.Hour,
		ImageStaleTTL:              720 * time.Hour,
		NegativeTTL:                5 * time.Minute,
		CacheSharePublic:           true,
		RewriteTMDBConfigImageHost: false,
		UpstreamConnectTimeout:     5 * time.Second,
		UpstreamHeaderTimeout:      10 * time.Second,
		UpstreamRequestTimeout:     30 * time.Second,
		UpstreamMaxRetries:         1,
		UpstreamRetryDelay:         100 * time.Millisecond,
		UpstreamAPIRPS:             40,
		UpstreamAPIBurst:           40,
		BreakerFailureThreshold:    5,
		BreakerResetTimeout:        30 * time.Second,
		ShutdownTimeout:            10 * time.Second,
		LogLevel:                   slog.LevelInfo,
	}
}

// LoadFromEnv loads configuration from process environment variables.
func LoadFromEnv() (Config, error) {
	cfg := Default()

	if v, ok := os.LookupEnv("ADDR"); ok && strings.TrimSpace(v) != "" {
		cfg.Addr = strings.TrimSpace(v)
	} else if port := strings.TrimSpace(os.Getenv("PORT")); port != "" {
		cfg.Addr = ":" + port
	}

	var err error
	if cfg.TMDBAPIOrigin, err = envURL("TMDB_API_ORIGIN", cfg.TMDBAPIOrigin); err != nil {
		return cfg, err
	}
	if cfg.TMDBImageOrigin, err = envURL("TMDB_IMAGE_ORIGIN", cfg.TMDBImageOrigin); err != nil {
		return cfg, err
	}
	if cfg.TVDBAPIOrigin, err = envURL("TVDB_API_ORIGIN", cfg.TVDBAPIOrigin); err != nil {
		return cfg, err
	}
	if cfg.TVDBArtworkOrigin, err = envURL("TVDB_ARTWORK_ORIGIN", cfg.TVDBArtworkOrigin); err != nil {
		return cfg, err
	}
	if cfg.TVDBLegacyOrigin, err = envURL("TVDB_LEGACY_ORIGIN", cfg.TVDBLegacyOrigin); err != nil {
		return cfg, err
	}

	if v, ok := os.LookupEnv("CACHE_DIR"); ok {
		cfg.CacheDir = strings.TrimSpace(v)
	}
	if mb, err := envInt64("CACHE_MEM_MAX_MB", cfg.CacheMemMaxBytes/(1024*1024), 0); err != nil {
		return cfg, err
	} else {
		cfg.CacheMemMaxBytes = mb * 1024 * 1024
	}
	if gb, err := envInt64("CACHE_DISK_MAX_GB", cfg.CacheDiskMaxBytes/(1024*1024*1024), 0); err != nil {
		return cfg, err
	} else {
		cfg.CacheDiskMaxBytes = gb * 1024 * 1024 * 1024
	}
	if mb, err := envInt64("CACHE_MAX_ENTRY_MB", cfg.CacheMaxEntryBytes/(1024*1024), 1); err != nil {
		return cfg, err
	} else {
		cfg.CacheMaxEntryBytes = mb * 1024 * 1024
	}

	if cfg.APITTL, err = envDuration("API_TTL", cfg.APITTL, false); err != nil {
		return cfg, err
	}
	if cfg.APIStaleTTL, err = envDuration("API_STALE_TTL", cfg.APIStaleTTL, true); err != nil {
		return cfg, err
	}
	if cfg.APIShortTTL, err = envDuration("API_SHORT_TTL", cfg.APIShortTTL, false); err != nil {
		return cfg, err
	}
	if cfg.APIShortStaleTTL, err = envDuration("API_SHORT_STALE_TTL", cfg.APIShortStaleTTL, true); err != nil {
		return cfg, err
	}
	if cfg.ImageTTL, err = envDuration("IMAGE_TTL", cfg.ImageTTL, false); err != nil {
		return cfg, err
	}
	if cfg.ImageStaleTTL, err = envDuration("IMAGE_STALE_TTL", cfg.ImageStaleTTL, true); err != nil {
		return cfg, err
	}
	if cfg.NegativeTTL, err = envDuration("NEGATIVE_TTL", cfg.NegativeTTL, true); err != nil {
		return cfg, err
	}

	if cfg.CacheSharePublic, err = envBool("CACHE_SHARE_PUBLIC", cfg.CacheSharePublic); err != nil {
		return cfg, err
	}
	if cfg.RewriteTMDBConfigImageHost, err = envBool("REWRITE_TMDB_CONFIG_IMAGE_HOST", cfg.RewriteTMDBConfigImageHost); err != nil {
		return cfg, err
	}

	if cfg.UpstreamConnectTimeout, err = envDuration("UPSTREAM_CONNECT_TIMEOUT", cfg.UpstreamConnectTimeout, false); err != nil {
		return cfg, err
	}
	if cfg.UpstreamHeaderTimeout, err = envDuration("UPSTREAM_HEADER_TIMEOUT", cfg.UpstreamHeaderTimeout, false); err != nil {
		return cfg, err
	}
	if cfg.UpstreamRequestTimeout, err = envDuration("UPSTREAM_REQUEST_TIMEOUT", cfg.UpstreamRequestTimeout, false); err != nil {
		return cfg, err
	}
	if cfg.UpstreamMaxRetries, err = envInt("UPSTREAM_MAX_RETRIES", cfg.UpstreamMaxRetries, 0); err != nil {
		return cfg, err
	}
	if cfg.UpstreamRetryDelay, err = envDuration("UPSTREAM_RETRY_DELAY", cfg.UpstreamRetryDelay, true); err != nil {
		return cfg, err
	}
	if cfg.UpstreamAPIRPS, err = envFloat("UPSTREAM_API_RPS", cfg.UpstreamAPIRPS, 0); err != nil {
		return cfg, err
	}
	defaultBurst := int(cfg.UpstreamAPIRPS)
	if defaultBurst < 1 {
		defaultBurst = 1
	}
	if cfg.UpstreamAPIBurst, err = envInt("UPSTREAM_API_BURST", defaultBurst, 1); err != nil {
		return cfg, err
	}
	if cfg.BreakerFailureThreshold, err = envInt("BREAKER_FAILURE_THRESHOLD", cfg.BreakerFailureThreshold, 1); err != nil {
		return cfg, err
	}
	if cfg.BreakerResetTimeout, err = envDuration("BREAKER_RESET_TIMEOUT", cfg.BreakerResetTimeout, false); err != nil {
		return cfg, err
	}
	if cfg.ShutdownTimeout, err = envDuration("SHUTDOWN_TIMEOUT", cfg.ShutdownTimeout, false); err != nil {
		return cfg, err
	}
	if cfg.LogLevel, err = envLogLevel("LOG_LEVEL", cfg.LogLevel); err != nil {
		return cfg, err
	}

	return cfg, nil
}

func mustParseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}

func envURL(key string, fallback *url.URL) (*url.URL, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid %s: %q", key, raw)
	}
	return u, nil
}

func envDuration(key string, fallback time.Duration, allowZero bool) (time.Duration, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %q (%w)", key, raw, err)
	}
	if d < 0 || (!allowZero && d == 0) {
		return 0, fmt.Errorf("invalid %s: must be positive (got %v)", key, d)
	}
	return d, nil
}

func envInt(key string, fallback, min int) (int, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < min {
		return 0, fmt.Errorf("invalid %s: %q", key, raw)
	}
	return v, nil
}

func envInt64(key string, fallback, min int64) (int64, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v < min {
		return 0, fmt.Errorf("invalid %s: %q", key, raw)
	}
	return v, nil
}

func envFloat(key string, fallback, min float64) (float64, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || v < min {
		return 0, fmt.Errorf("invalid %s: %q", key, raw)
	}
	return v, nil
}

func envBool(key string, fallback bool) (bool, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	v, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, fmt.Errorf("invalid %s: %q", key, raw)
	}
	return v, nil
}

func envLogLevel(key string, fallback slog.Level) (slog.Level, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return fallback, fmt.Errorf("invalid %s: %q", key, raw)
	}
}
