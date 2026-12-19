package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/carlos-sarmiento/tambo-router/internal/auth"
	"github.com/carlos-sarmiento/tambo-router/internal/config"
	dockerdiscovery "github.com/carlos-sarmiento/tambo-router/internal/docker"
	"github.com/carlos-sarmiento/tambo-router/internal/modelmetadata"
	"github.com/carlos-sarmiento/tambo-router/internal/proxy"
	"github.com/carlos-sarmiento/tambo-router/internal/router"
	"github.com/carlos-sarmiento/tambo-router/internal/slots"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.FromEnv()
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(2)
	}
	if cfg.BearerToken == "" {
		logger.Warn("TAMBO_BEARER_TOKEN is empty; /v1 endpoints will not require authentication")
	}

	store := router.NewStore()
	dockerClient, err := dockerdiscovery.NewClient(cfg.DockerSocket, logger)
	if err != nil {
		logger.Error("failed to create docker client", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	manager := dockerdiscovery.Manager{
		Scanner:        dockerClient,
		Events:         dockerClient.Docker(),
		Store:          store,
		ResyncInterval: cfg.ResyncInterval,
		Logger:         logger,
	}
	go manager.Run(ctx)

	px := proxy.New(cfg.UpstreamTimeout, cfg.Retries, cfg.RetryBackoff, logger)
	px.TrustedProxies = cfg.TrustedProxies
	handler := router.Handler{
		Store:               store,
		Proxy:               px,
		Auth:                auth.Middleware{Token: cfg.BearerToken},
		Logger:              logger,
		ModelMetadata:       modelmetadata.New(logger),
		MaxRequestBodyBytes: int64(cfg.MaxRequestBodyBytes),
		RequestLog: router.RequestLogOptions{
			Enabled:                 cfg.RequestLogging,
			IncludeBody:             cfg.RequestLoggingBodies,
			IncludeSensitiveHeaders: cfg.RequestLogSensitiveHeaders,
			MaxBodyBytes:            int64(cfg.RequestLogMaxBodyBytes),
		},
		Slots: slots.NewReporter(cfg.Parallel),
	}
	server := &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	logger.Info("starting tambo", "listen", cfg.Listen, "docker_socket", cfg.DockerSocket, "parallel", cfg.Parallel, "request_logging", cfg.RequestLogging, "request_log_bodies", cfg.RequestLoggingBodies, "request_log_sensitive_headers", cfg.RequestLogSensitiveHeaders, "trusted_proxies", len(cfg.TrustedProxies))
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server failed", "error", err)
		os.Exit(1)
	}
	logger.Info("tambo stopped")
}
