// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/fuseone/event-gateway/internal/config"
	"github.com/fuseone/event-gateway/internal/handler"
	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/schema"
	"github.com/fuseone/event-gateway/internal/sealing"
	"github.com/fuseone/event-gateway/internal/service"
	"github.com/fuseone/event-gateway/internal/stream"
	"github.com/fuseone/event-gateway/internal/webhook"
	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	logger, _ := zap.NewProduction()
	defer logger.Sync()

	cfg, err := config.Load()
	if err != nil {
		logger.Fatal("load config", zap.Error(err))
	}
	if err := cfg.Validate(); err != nil {
		logger.Fatal("invalid config", zap.Error(err))
	}

	// Database connection pool
	poolCfg, err := pgxpool.ParseConfig(cfg.Database.DSN())
	if err != nil {
		logger.Fatal("parse db config", zap.Error(err))
	}
	poolCfg.MaxConns = 10
	poolCfg.MinConns = 2

	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		logger.Fatal("connect to database", zap.Error(err))
	}
	defer pool.Close()

	if err := pool.Ping(context.Background()); err != nil {
		logger.Fatal("ping database", zap.Error(err))
	}
	logger.Info("connected to database")

	// Initialize components
	repo := repository.NewEventApiRepository(pool, logger)
	// The backend seals broker credentials and webhook secrets with
	// GATEWAY_CONFIG_KEY when it has one.
	var sealer *sealing.Sealer
	if cfg.Server.GatewayConfigKey != "" {
		sealer = sealing.New(cfg.Server.GatewayConfigKey)
	} else {
		logger.Warn("GATEWAY_CONFIG_KEY is not set: connections and webhooks whose secrets the backend sealed cannot be used")
	}
	repo.SetSealer(sealer)
	providerPool := stream.NewProviderPool(logger)
	configMgr := service.NewConfigManager(repo, providerPool, logger)

	// Load all active event APIs
	if err := configMgr.LoadAll(context.Background()); err != nil {
		logger.Warn("initial config load failed (will retry via LISTEN)", zap.Error(err))
	}

	// Metrics collector
	collector := metrics.NewCollector()

	// Schema validator
	schemaValidator := schema.NewValidator(repo, logger)
	schemaValidator.LoadAll(context.Background(), configMgr.ListAll())

	// Access rules: the key fuseone-gw sends and the rules per consumer.
	// Until they load, every topic request is refused.
	permRepo := repository.NewPermissionRepository(pool, logger)
	access := egmw.NewAccess(cfg.Server.GatewayKey, logger)

	// Webhook engine
	webhookRepo := repository.NewWebhookRepository(pool, logger)
	webhookRepo.SetSealer(sealer)
	webhookEngine := webhook.NewEngine(configMgr, webhookRepo, collector, logger)

	// Start PostgreSQL LISTEN for config changes
	pgListener := repository.NewPGListener(pool, logger)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pgListener.Listen(ctx, "event_api_config_changed", func(payload string) {
		configMgr.OnConfigChanged(payload)
		webhookEngine.OnConfigChanged(ctx)
		// Reload schema for changed event API
		if id, err := uuid.Parse(payload); err == nil {
			if api, ok := configMgr.GetByID(id); ok {
				schemaValidator.Reload(ctx, id, api.SchemaValidation)
			}
		}
	})
	go pgListener.Listen(ctx, "webhook_subscription_changed", func(payload string) {
		webhookEngine.OnSubscriptionChanged(ctx, payload)
	})
	go pgListener.Listen(ctx, "event_schema_changed", func(payload string) {
		if id, err := uuid.Parse(payload); err == nil {
			if api, ok := configMgr.GetByID(id); ok {
				schemaValidator.Reload(ctx, id, api.SchemaValidation)
			}
		}
	})
	// Each (re)subscription reloads the rules, so a change notified while
	// the listener was away is not missed. A burst of changes reloads once.
	reloadAccess := coalesce(ctx, func() { loadAccessRules(ctx, permRepo, access, logger) })
	go pgListener.ListenAndResync(ctx, "event_api_permission_changed", reloadAccess, func(string) { reloadAccess() })

	// Start webhook delivery engine
	go webhookEngine.Start(ctx)

	// HTTP Router
	r := chi.NewRouter()
	r.Use(chimw.RealIP)
	r.Use(chimw.Recoverer)
	r.Use(egmw.RequestID)

	cgHandler := handler.NewConsumerGroupsHandler(configMgr, logger)

	mountOps(r, opsDeps{
		token: cfg.Server.InternalToken,
		health: handler.NewHealth(handler.HealthDeps{
			DB:          pool,
			RulesLoaded: access.Loaded,
			EventAPIs:   configMgr.ListAll,
		}),
		reload:        handler.NewReloadHandler(configMgr).Handle,
		metrics:       handler.NewMetricsHandler(collector).Handle,
		listGroups:    cgHandler.List,
		describeGroup: cgHandler.Describe,
		resetGroup:    cgHandler.ResetOffsets,
		logger:        logger,
	})

	mountTopics(r, topicDeps{
		apis:           configMgr,
		access:         access,
		collector:      collector,
		validator:      schemaValidator,
		sseKeepAliveMs: cfg.Kafka.SSEKeepAliveMs,
		logger:         logger,
	})

	// HTTP Server
	srv := &http.Server{
		Addr:        fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:     r,
		IdleTimeout: time.Duration(cfg.Server.IdleTimeout) * time.Second,
		// No ReadTimeout/WriteTimeout — SSE needs unlimited
	}

	// Start server
	go func() {
		logger.Info("event gateway starting", zap.Int("port", cfg.Server.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("listen", zap.Error(err))
		}
	}()

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("shutting down...")
	cancel() // Stop PG listener

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Duration(cfg.Server.ShutdownSec)*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("server shutdown", zap.Error(err))
	}

	providerPool.Close()
	logger.Info("event gateway stopped")
}
