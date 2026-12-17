package config

import (
	"log/slog"
	"testing"
	"time"
)

func TestDefaultTTL(t *testing.T) {
	cfg := Default()
	if cfg.APITTL != 1*time.Hour || cfg.APIStaleTTL != 24*time.Hour {
		t.Fatalf("unexpected default API TTL: fresh=%v stale=%v", cfg.APITTL, cfg.APIStaleTTL)
	}
}

func TestLoadFromEnvOverridesAndValidation(t *testing.T) {
	t.Setenv("ADDR", ":8080")
	t.Setenv("CACHE_DIR", "")
	t.Setenv("CACHE_MEM_MAX_MB", "512")
	t.Setenv("CACHE_DISK_MAX_GB", "20")
	t.Setenv("API_TTL", "24h")
	t.Setenv("CACHE_SHARE_PUBLIC", "false")
	t.Setenv("REWRITE_TMDB_CONFIG_IMAGE_HOST", "true")
	t.Setenv("LOG_LEVEL", "debug")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.Addr != ":8080" || cfg.CacheDir != "" || cfg.CacheMemMaxBytes != 512*1024*1024 || cfg.CacheDiskMaxBytes != 20*1024*1024*1024 {
		t.Fatalf("unexpected cfg sizing: %+v", cfg)
	}
	if cfg.APITTL != 24*time.Hour || cfg.CacheSharePublic || !cfg.RewriteTMDBConfigImageHost || cfg.LogLevel != slog.LevelDebug {
		t.Fatalf("unexpected cfg flags: %+v", cfg)
	}

	t.Setenv("TMDB_API_ORIGIN", "not-a-url")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("expected invalid origin error")
	}
}
