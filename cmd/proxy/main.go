package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/xxllllll/tmdb-proxy/internal/cache"
	"github.com/xxllllll/tmdb-proxy/internal/config"
	"github.com/xxllllll/tmdb-proxy/internal/metrics"
	"github.com/xxllllll/tmdb-proxy/internal/proxy"
	"github.com/xxllllll/tmdb-proxy/internal/router"
	"github.com/xxllllll/tmdb-proxy/internal/upstream"
)

func main() {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error("config.load_failed", "error", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))
	slog.SetDefault(logger)

	reg := metrics.New()
	memCache := cache.NewMemCache(cfg.CacheMemMaxBytes)

	var diskCache *cache.DiskCache
	if cfg.CacheDir != "" && cfg.CacheDiskMaxBytes > 0 {
		diskCache, err = cache.NewDiskCache(cfg.CacheDir, cfg.CacheDiskMaxBytes, logger)
		if err != nil {
			logger.Error("cache.disk.init_failed", "dir", cfg.CacheDir, "error", err)
			os.Exit(1)
		}
		defer diskCache.Close()
	}

	newClient := func(provider string, origin *url.URL, rps float64, burst int) *upstream.Client {
		return upstream.NewClient(upstream.Options{
			Provider:       provider,
			Origin:         origin,
			ConnectTimeout: cfg.UpstreamConnectTimeout,
			HeaderTimeout:  cfg.UpstreamHeaderTimeout,
			RequestTimeout: cfg.UpstreamRequestTimeout,
			MaxRetries:     cfg.UpstreamMaxRetries,
			RetryDelay:     cfg.UpstreamRetryDelay,
			RPS:            rps,
			Burst:          burst,
			Breaker:        upstream.NewBreaker(cfg.BreakerFailureThreshold, cfg.BreakerResetTimeout),
			Metrics:        reg,
		})
	}

	clients := map[string]*upstream.Client{
		router.ProviderTMDBAPI:     newClient(router.ProviderTMDBAPI, cfg.TMDBAPIOrigin, cfg.UpstreamAPIRPS, cfg.UpstreamAPIBurst),
		router.ProviderTMDBImage:   newClient(router.ProviderTMDBImage, cfg.TMDBImageOrigin, 0, 0),
		router.ProviderTVDBAPI:     newClient(router.ProviderTVDBAPI, cfg.TVDBAPIOrigin, cfg.UpstreamAPIRPS, cfg.UpstreamAPIBurst),
		router.ProviderTVDBArtwork: newClient(router.ProviderTVDBArtwork, cfg.TVDBArtworkOrigin, 0, 0),
		router.ProviderTVDBLegacy:  newClient(router.ProviderTVDBLegacy, cfg.TVDBLegacyOrigin, 0, 0),
	}

	handler := proxy.NewHandler(proxy.Dependencies{
		Config:  cfg,
		Mem:     memCache,
		Disk:    diskCache,
		Clients: clients,
		Metrics: reg,
		Logger:  logger,
	})
	defer handler.Close()

	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           handler,
		Protocols:         &protocols,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	logger.Info("startup",
		"addr", cfg.Addr,
		"tmdb_api", cfg.TMDBAPIOrigin.String(),
		"tmdb_image", cfg.TMDBImageOrigin.String(),
		"tvdb_api", cfg.TVDBAPIOrigin.String(),
		"tvdb_artwork", cfg.TVDBArtworkOrigin.String(),
		"tvdb_legacy", cfg.TVDBLegacyOrigin.String(),
		"cache_dir", cfg.CacheDir,
		"cache_mem_mb", cfg.CacheMemMaxBytes/(1024*1024),
		"cache_disk_gb", cfg.CacheDiskMaxBytes/(1024*1024*1024),
		"cache_share_public", cfg.CacheSharePublic,
		"rewrite_tmdb_config_image_host", cfg.RewriteTMDBConfigImageHost,
	)

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	select {
	case err := <-errCh:
		if err != nil {
			logger.Error("server.failed", "error", err)
			os.Exit(1)
		}
	case sig := <-sigCh:
		logger.Info("shutdown.started", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			logger.Error("shutdown.failed", "error", err)
			os.Exit(1)
		}
		logger.Info("shutdown.complete")
	}
}
