// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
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
	"github.com/fuseone/event-gateway/internal/telemetry"
	"github.com/fuseone/event-gateway/internal/webhook"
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
		logger.Warn("GATEWAY_CONFIG_KEY is not set: connections with sealed credentials are unavailable and deliveries with sealed signing secrets stay pending")
	}
	repo.SetSealer(sealer)
	providerPool := stream.NewProviderPool(stream.Settings{Kafka: stream.KafkaSettings{
		MaxPollRecords:  cfg.Kafka.MaxPollRecords,
		SessionTimeout:  time.Duration(cfg.Kafka.SessionTimeoutMs) * time.Millisecond,
		Heartbeat:       time.Duration(cfg.Kafka.HeartbeatMs) * time.Millisecond,
		MaxMessageBytes: cfg.Kafka.MaxMessageBytes,
	}}, logger)
	configMgr := service.NewConfigManager(repo, providerPool, logger)

	// Load all active event APIs
	if err := configMgr.LoadAll(context.Background()); err != nil {
		logger.Warn("initial config load failed (retried when the listener subscribes)", zap.Error(err))
	}

	// Metrics: Prometheus reads the counters on the metrics listener, and
	// the flusher writes each minute to the console's table.
	collector := metrics.NewCollector()

	// Traces: recorded and exported when an OTLP endpoint is set.
	tracerProvider, shutdownTracing, err := telemetry.Setup(context.Background())
	if err != nil {
		logger.Fatal("set up tracing", zap.Error(err))
	}

	// Schema validator
	schemaValidator := schema.NewValidator(repo, logger)
	schemaValidator.LoadAll(context.Background(), configMgr.ListAll())

	// Access rules: the key fuseone-gw sends and the rules per consumer.
	// Until they load, every topic request is refused.
	permRepo := repository.NewPermissionRepository(pool, logger)
	access := egmw.NewAccess(cfg.Server.GatewayKey, logger)

	// Webhooks: the engine records each message's deliveries, the sender
	// sends them, and the janitor deletes the finished ones.
	webhookRepo := repository.NewWebhookRepository(pool, logger)
	webhookRepo.SetSealer(sealer)
	webhookSender := webhook.NewSender(webhookRepo, collector, logger)
	webhookEngine := webhook.NewEngine(configMgr, webhookRepo, webhookSender, logger)

	// Start PostgreSQL LISTEN for config changes
	pgListener := repository.NewPGListener(pool, logger)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watch := configWatch{
		listener: pgListener,
		configs:  configMgr,
		webhooks: webhookEngine,
		schemas:  schemaValidator,
		logger:   logger,
	}
	watch.run(ctx)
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

	// Start webhook delivery
	var webhooksDone sync.WaitGroup
	webhooksDone.Add(2)
	go func() { defer webhooksDone.Done(); webhookSender.Run(ctx) }()
	go func() {
		defer webhooksDone.Done()
		webhook.RunJanitor(ctx, webhookRepo, time.Duration(cfg.Webhook.DeliveryRetentionDays)*24*time.Hour, logger)
	}()
	go webhookEngine.Start(ctx)

	flusher := metrics.NewFlusher(collector, repository.NewMetricsRepository(pool), metricsInstance(cfg.Metrics.Instance), logger)
	flusherDone := make(chan struct{})
	go func() {
		defer close(flusherDone)
		flusher.Run(ctx, time.Duration(cfg.Metrics.RetentionDays)*24*time.Hour)
	}()

	// HTTP Router
	accessLogger, err := accessLogConfig().Build()
	if err != nil {
		logger.Fatal("set up access log", zap.Error(err))
	}
	defer accessLogger.Sync()
	r := newHTTPRouter()
	r.Use(chimw.RealIP)
	r.Use(egmw.RequestID)
	r.Use(egmw.Observe(accessLogger, tracerProvider.Tracer("github.com/fuseone/event-gateway"), cfg.Log.Access))
	r.Use(chimw.Recoverer)

	cgHandler := handler.NewConsumerGroupsHandler(configMgr, logger)

	mountOps(r, opsDeps{
		token: cfg.Server.InternalToken,
		health: handler.NewHealth(handler.HealthDeps{
			DB:          pool,
			RulesLoaded: access.Loaded,
			EventAPIs:   configMgr.ListAll,
		}),
		reload:        handler.NewReloadHandler(func() error { return watch.refresh(ctx) }, configMgr.Count).Handle,
		listGroups:    cgHandler.List,
		describeGroup: cgHandler.Describe,
		resetGroup:    cgHandler.ResetOffsets,
		logger:        logger,
	})

	mountTopics(r, topicDeps{
		apis:              configMgr,
		access:            access,
		collector:         collector,
		validator:         schemaValidator,
		sseKeepAliveMs:    cfg.Kafka.SSEKeepAliveMs,
		maxBody:           cfg.HTTP.MaxBodyBytes,
		maxConsume:        cfg.HTTP.MaxConsumeMessages,
		wsMaxMessageBytes: cfg.Server.WebSocketMaxMessageBytes,
		logger:            logger,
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

	var metricsSrv *http.Server
	if cfg.Metrics.Port != 0 {
		metricsSrv = &http.Server{
			Addr:              fmt.Sprintf(":%d", cfg.Metrics.Port),
			Handler:           metricsRouter(collector, apiInfos(configMgr.ListAll)),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       time.Duration(cfg.Server.IdleTimeout) * time.Second,
		}
		go func() {
			logger.Info("metrics listener starting", zap.Int("port", cfg.Metrics.Port))
			if err := metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Fatal("listen metrics", zap.Error(err))
			}
		}()
	}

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

	// Deliveries being sent are left to their lease.
	webhooksDone.Wait()
	// The requests ended: write the minute under way.
	<-flusherDone
	flusher.Final(context.Background())
	if metricsSrv != nil {
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			logger.Error("metrics listener shutdown", zap.Error(err))
		}
	}
	if err := shutdownTracing(shutdownCtx); err != nil {
		logger.Warn("sending the last spans", zap.Error(err))
	}
	providerPool.Close()
	logger.Info("event gateway stopped")
}

// Zap samples by level and message. Every access line says "request", so
// keep sampling on the operational logger only.
func accessLogConfig() zap.Config {
	cfg := zap.NewProductionConfig()
	cfg.Sampling = nil
	return cfg
}

// metricsInstance names this replica's metrics rows: METRICS_INSTANCE, or
// the host name (the pod's name in Kubernetes).
func metricsInstance(configured string) string {
	if configured != "" {
		return configured
	}
	if host, err := os.Hostname(); err == nil && host != "" && len(host) <= config.MaxInstanceLen {
		return host
	}
	return "event-gateway"
}
