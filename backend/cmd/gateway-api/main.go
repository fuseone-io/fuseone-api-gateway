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

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/apiv1"
	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/handler"
	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/service"
)

func main() {
	logger, _ := zap.NewProduction()
	defer logger.Sync()

	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		logger.Fatal("failed to load config", zap.Error(err))
	}

	// Database connection
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	poolCfg, err := pgxpool.ParseConfig(cfg.Database.DSN())
	if err != nil {
		logger.Fatal("failed to parse database config", zap.Error(err))
	}
	poolCfg.MaxConns = cfg.Database.MaxConns
	poolCfg.MinConns = cfg.Database.MinConns
	// A write the plans budget refuses is answered as such (see
	// middleware.PlanSnapshotBudget).
	poolCfg.ConnConfig.Tracer = repository.SnapshotRefusalTracer{}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		logger.Fatal("failed to create database pool", zap.Error(err))
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		logger.Fatal("failed to ping database", zap.Error(err))
	}
	logger.Info("database connected")

	// Run migrations
	if err := database.RunMigrations(ctx, pool, logger); err != nil {
		logger.Fatal("failed to run migrations", zap.Error(err))
	}

	// Initialize repositories
	userRepo := repository.NewUserRepository(pool)
	auditRepo := repository.NewAuditRepository(pool)
	apiTokenRepo := repository.NewAPITokenRepository(pool)
	secretRepo := repository.NewSecretRepository(pool)
	apiDefRepo := repository.NewApiDefinitionRepository(pool)
	debugLogRepo := repository.NewDebugLogRepository(pool)
	alertRepo := repository.NewAlertRepository(pool)
	notifContactRepo := repository.NewNotificationContactRepository(pool)
	envRepo := repository.NewEnvironmentRepository(pool)
	settingsRepo := repository.NewSettingsRepository(pool)
	deployRepo := repository.NewApiDeploymentRepository(pool)
	promoRepo := repository.NewPromotionRequestRepository(pool)
	subRepo := repository.NewSubscriptionRepository(pool)
	testSuiteRepo := repository.NewTestSuiteRepository(pool)
	testRunRepo := repository.NewTestRunRepository(pool)
	syntheticMonitorRepo := repository.NewSyntheticMonitorRepository(pool)
	slaRepo := repository.NewSLARepository(pool)

	// Initialize services
	authService := service.NewAuthService(userRepo, &cfg.Auth)
	cryptoService := service.NewCryptoService(cfg.Secrets.EncryptionKey)
	registry := service.NewAPISIXClientRegistry(envRepo, logger)
	// The gateway configuration lives in Postgres, which the control plane
	// streams to the fuseone-gw data planes.
	gatewayConfigRepo := repository.NewGatewayConfigRepository(pool)
	registry.SetStore(gatewayConfigRepo)
	dataPlaneRepo := repository.NewDataPlaneRepository(pool)
	// environments on fuseone-gw: the gateway's status from their data planes
	registry.SetDataPlanes(dataPlaneRepo)
	// environments on fuseone-gw: upstream health from their data planes
	registry.SetHealth(dataPlaneRepo)
	// Certificates are recorded with their keys, and secret managers with
	// their credentials, sealed for the control plane.
	var sealer *sealing.Sealer
	if cfg.Secrets.GatewayConfigKey != "" {
		sealer = sealing.New(cfg.Secrets.GatewayConfigKey)
		registry.SetSealer(sealer)
		sealStoredSecretCredentials(ctx, envRepo, gatewayConfigRepo, sealer, logger)
		sealStoredEventSecrets(ctx, pool, sealer, logger)
	} else {
		logger.Warn("GATEWAY_CONFIG_KEY is not set: certificates reach fuseone-gw data planes without their keys, " +
			"and secret manager credentials, broker credentials and webhook secrets are stored in clear")
	}

	// Initialize services (domain)
	secretResolver := service.NewSecretResolver(secretRepo, cryptoService)
	apiDefService := service.NewApiDefinitionService(apiDefRepo, deployRepo, registry, secretResolver, logger)
	// Changes outside a publication keep the APIs protected by plans as
	// their adhesion check requires.
	gatewayConfigRepo.SetChangeGuard(apiDefService.CheckAdheredAPIs)

	// Initialize middleware
	auditLogger := middleware.NewAuditLogger(auditRepo, logger)

	// Initialize handlers
	authHandler := handler.NewAuthHandler(authService, userRepo, auditLogger, logger)
	profileHandler := handler.NewProfileHandler(userRepo, auditLogger, logger)
	healthHandler := handler.NewHealthHandler(pool, registry)
	dashboardHandler := handler.NewDashboardHandler(registry, alertRepo)
	pluginHandler := handler.NewPluginHandler(registry, auditLogger)
	auditHandler := handler.NewAuditHandler(auditRepo)
	secretHandler := handler.NewSecretHandler(secretRepo, cryptoService, auditLogger)
	apiDefHandler := handler.NewApiDefinitionHandler(apiDefService, auditLogger)

	// Analytics proxy (pluggable backend: PostgreSQL / ClickHouse / Elasticsearch)
	analyticsProxy := repository.NewAnalyticsProxy(pool, logger)
	analyticsHandler := handler.NewAnalyticsBackendHandler(analyticsProxy, settingsRepo, auditLogger, logger)
	// Route names and the gateway's engine for the Prometheus backend: set
	// before the stored backend is opened (it keeps the resolver), refreshed
	// by its own loop below whether or not the internal scraper runs
	routeResolver := service.NewRouteNameResolver(registry.Fallback(), logger)
	// the routes of every environment, each through its own client: the
	// metrics of any of them resolve (the scrapers share this resolver)
	routeResolver.SetEnvironments(envRepo, registry)
	analyticsHandler.SetRouteResolver(routeResolver)
	analyticsHandler.SetSealer(sealer)
	analyticsHandler.InitFromSettings(context.Background())

	upstreamHealthHandler := handler.NewUpstreamHealthHandler(registry, apiDefRepo)
	metricsHandler := handler.NewMetricsHandler(analyticsProxy)
	aiMetricsRepo := repository.NewAIMetricsRepository(pool)
	aiMetricsHandler := handler.NewAIMetricsHandler(aiMetricsRepo)
	// each environment's metrics (the default one's with those no
	// environment claims)
	metricsHandler.UseEnvironments(service.MetricsScope(envRepo))
	aiMetricsHandler.UseEnvironments(service.MetricsScope(envRepo))
	alertHandler := handler.NewAlertHandler(alertRepo, auditLogger)
	alertNotifier := service.NewAlertNotifier(logger)
	reportGenerator := service.NewReportGenerator(analyticsProxy)
	reportHandler := handler.NewReportHandler(reportGenerator)
	notifContactHandler := handler.NewNotificationContactHandler(notifContactRepo, alertNotifier, auditLogger)

	// Promotion service + handler
	promotionService := service.NewPromotionService(promoRepo, deployRepo, apiDefRepo, apiDefService, logger)
	promotionHandler := handler.NewPromotionHandler(promotionService, auditLogger)

	// Subscription service + handler
	// portal subscriptions' keys are sealed with the secrets' key
	// an issued key waits a little for the gateways to confirm it, so the
	// portal can tell where they have not yet
	streamRepo := repository.NewStreamRepository(pool)
	subscriptionService := service.NewSubscriptionService(subRepo, deployRepo, envRepo, registry, logger).
		WithPortalKeys(cryptoService).WithCapabilities(streamRepo, 3*time.Second, 200*time.Millisecond)
	subscriptionHandler := handler.NewSubscriptionHandler(subscriptionService, auditLogger)
	// a deployment gives the API's subscribers their plan in its environment
	// (and takes it from one the API left): at once, off the request; what
	// fails is left marked to the retry worker
	apiDefService.OnDeployed(func(_ context.Context, api uuid.UUID) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := subscriptionService.ProvisionAPI(ctx, api); err != nil {
				logger.Warn("plans not yet provisioned after a deploy", zap.String("api", api.String()), zap.Error(err))
			}
		}()
	})

	// User & Role management handlers
	userHandler := handler.NewUserHandler(userRepo, auditLogger, logger)
	userHandler.OnAccountDisabled(subscriptionService.RetirePortalConsumers)
	roleHandler := handler.NewRoleHandler(userRepo, auditLogger)

	// Settings handler
	settingsHandler := handler.NewSettingsHandler(settingsRepo, auditLogger)

	// OAuth
	oauthProviderRepo := repository.NewOAuthProviderRepository(pool)
	oauthService := service.NewOAuthService(oauthProviderRepo, userRepo, authService, &cfg.Auth, logger)
	oauthProviderHandler := handler.NewOAuthProviderHandler(oauthProviderRepo, auditLogger)
	oauthAuthHandler := handler.NewOAuthAuthHandler(oauthService, logger)

	// Portal
	portalRepo := repository.NewPortalRepository(pool)
	portalHandler := handler.NewPortalHandler(portalRepo, userRepo, subscriptionService, authService, auditLogger, logger)

	// Testing services
	testExecutor := service.NewTestExecutor(logger)

	// Testing handlers
	testSuiteHandler := handler.NewTestSuiteHandler(testSuiteRepo, testRunRepo, testExecutor, auditLogger)
	testRunHandler := handler.NewTestRunHandler(testRunRepo)
	syntheticMonitorHandler := handler.NewSyntheticMonitorHandler(syntheticMonitorRepo, auditLogger)
	slaHandler := handler.NewSLAHandler(slaRepo, auditLogger)

	// Service Mesh
	meshSvc := service.NewMeshService(registry, logger)
	meshHandler := handler.NewServiceMeshHandler(meshSvc)

	// Kafka
	kafkaConnRepo := repository.NewKafkaConnectionRepository(pool)
	kafkaConnRepo.SetSealer(sealer)
	kafkaHandler := handler.NewKafkaHandler(kafkaConnRepo, auditLogger, logger)

	// Event APIs
	eventApiRepo := repository.NewEventApiRepository(pool)
	eventApiDeployer := service.NewEventApiDeployer(eventApiRepo, deployRepo, registry, cfg.Kafka.EventGatewayURL, logger)
	eventApiHandler := handler.NewEventApiHandler(eventApiRepo, eventApiDeployer, auditLogger)
	promotionService.UseEventApis(eventApiDeployer)

	// Webhooks
	webhookRepo := repository.NewWebhookRepository(pool)
	webhookRepo.SetSealer(sealer)
	webhookHandler := handler.NewWebhookHandler(webhookRepo, auditLogger)

	// Event API Permissions
	permRepo := repository.NewEventApiPermissionRepository(pool)
	permHandler := handler.NewEventApiPermissionHandler(permRepo, auditLogger)

	// LLM (AI Assistant)
	llmRepo := repository.NewLLMRepository(pool)
	llmSvc := service.NewLLMService(llmRepo, cryptoService, logger)
	llmHandler := handler.NewLLMHandler(llmRepo, llmSvc, cryptoService, auditLogger)

	// Event Gateway metrics: every replica writes its own rows each minute.
	egMetricsHandler := handler.NewEGMetricsHandler(pool, logger)
	if cfg.Kafka.EventGatewayInternalURL != "" && cfg.Kafka.EventGatewayToken == "" {
		logger.Warn("no " + service.EventGatewayTokenEnv + ": the Event Gateway will refuse consumer group calls")
	}

	// Consumer Groups (proxy to Event Gateway)
	cgHandler := handler.NewConsumerGroupsHandler(cfg.Kafka.EventGatewayInternalURL, cfg.Kafka.EventGatewayToken, logger)

	// Event Schemas
	eventSchemaRepo := repository.NewEventSchemaRepository(pool)
	eventSchemaHandler := handler.NewEventSchemaHandler(eventSchemaRepo)

	// Backup & Restore
	// every environment, from the store
	backupService := service.NewBackupService(settingsRepo, cryptoService, logger)
	backupService.SetEnvironments(envRepo, gatewayConfigRepo, registry)
	// A restore leaves the portal subscriptions' consumers out: they are
	// written again from the subscriptions, what fails left to the worker.
	backupService.OnRestored(func(ctx context.Context) {
		if err := subscriptionService.ReconcilePortalConsumers(context.WithoutCancel(ctx)); err != nil {
			logger.Warn("portal consumers left to retry after the restore", zap.Error(err))
		}
	})
	backupHandler := handler.NewBackupHandler(backupService, settingsRepo, cryptoService, auditLogger, logger)

	// Platform flows: fuseone-gw only, kept in the control plane's store.
	// The request's environment; uuid.Nil means the default one.
	envOf := func(ctx context.Context, env uuid.UUID) (uuid.UUID, error) {
		if env != uuid.Nil {
			return env, nil
		}
		def, err := envRepo.GetDefault(ctx)
		if err != nil {
			return uuid.Nil, err
		}
		if def == nil {
			return uuid.Nil, fmt.Errorf("no default environment")
		}
		return def.ID, nil
	}
	platformFlowHandler := handler.NewPlatformFlowHandler(gatewayConfigRepo, envOf, auditLogger)
	// WAF profiles: fuseone-gw only too, bound by the routes and services
	// they name and by platform flows.
	wafProfileHandler := handler.NewWafProfileHandler(gatewayConfigRepo, envOf, auditLogger)
	listHandler := handler.NewListHandler(gatewayConfigRepo, envOf, auditLogger)
	// fuseone-gw data planes: listed and revoked here, issued with the CLI.
	// The GeoIP database the control plane streams: set up here, downloaded
	// by the control plane (or at once, by "update now").
	geoipRepo := repository.NewGeoipRepository(pool)
	geoipUpdater := service.NewGeoipUpdater(geoipRepo, sealer, logger)
	if u := os.Getenv("GEOIP_DOWNLOAD_URL"); u != "" {
		geoipUpdater.BaseURL = u
	}
	geoipHandler := handler.NewGeoipHandler(geoipRepo, geoipUpdater, sealer, auditLogger)
	dataPlaneHandler := handler.NewDataPlaneHandler(dataPlaneRepo,
		gatewayConfigRepo, envOf, auditLogger).WithCapabilities(streamRepo)

	// Access logs: each environment's log engine (fuseone-gw's log store,
	// read through `fuseone-gw logs serve`).
	logsHandler := handler.NewLogsHandler(repository.NewLogEngineRepository(pool), cryptoService, envOf,
		func(ctx context.Context, id uuid.UUID) (string, error) {
			env, err := envRepo.GetByID(ctx, id)
			if err != nil {
				return "", err
			}
			if env == nil {
				return "", fmt.Errorf("environment %s not found", id)
			}
			return env.Slug, nil
		}, auditLogger)

	// Environment handler
	envHandler := handler.NewEnvironmentHandler(envRepo, auditLogger, logger)
	envHandler.SetRegistry(registry)

	// Tracing (uses analytics proxy for storage)
	traceCollector := service.NewTraceCollector(&cfg.Tracing, analyticsProxy, logger)
	systemPolicies := service.NewSystemPolicies(registry.Fallback(), &cfg.Tracing, logger)
	systemPolicies.SetFlowStore(gatewayConfigRepo, func(ctx context.Context) (uuid.UUID, bool) {
		env, err := envRepo.GetDefault(ctx)
		if err != nil || env == nil {
			return uuid.Nil, false
		}
		return env.ID, true
	})
	// every environment gets the platform's policies, through its own client
	systemPolicies.SetEnvironments(envRepo, registry)
	// the tracing setting saved from the console is the one in force, on
	// every instance of the API
	systemPolicies.SetTracingStore(settingsRepo)
	// Load the saved switch before accepting the first trace. Later changes
	// arrive through FollowSettings, including those made on another replica.
	tracingCtx, cancelTracing := context.WithTimeout(context.Background(), 5*time.Second)
	systemPolicies.Reload(tracingCtx)
	cancelTracing()
	traceCollector.Follow(systemPolicies.Current)
	envHandler.OnSaved(func(_ context.Context, env model.Environment) {
		// off the request: an Admin API that does not answer does not hold
		// the save up
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_ = systemPolicies.EnsureIn(ctx, env)
		}()
	})
	traceHandler := handler.NewTraceHandler(analyticsProxy, traceCollector, &cfg.Tracing, systemPolicies, settingsRepo, apiDefRepo, logger)

	// Debug / Troubleshooting
	debugHub := service.NewDebugHub()
	debugLogHandler := handler.NewDebugLogHandler(debugLogRepo, debugHub, registry, auditLogger, apiDefRepo, logger, cfg.Debug.CallbackURL)

	// APISIX resource handlers
	routeHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "routes")
	serviceHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "services")
	upstreamHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "upstreams")
	consumerHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "consumers")
	consumerGroupHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "consumer_groups")
	sslHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "ssls")
	globalRuleHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "global_rules")
	pluginConfigHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "plugin_configs")
	pluginMetadataHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "plugin_metadata")
	streamRouteHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "stream_routes")
	apisixSecretHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "secrets")
	protoHandler := handler.NewAPISIXResourceHandler(registry, auditLogger, "protos")

	// Setup router
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.SetTrustedProxies(nil)
	r.Use(gin.Recovery())
	logger.Info("CORS allowed origins", zap.Strings("origins", cfg.Server.CORSOrigins))
	r.Use(cors.New(cors.Config{
		AllowOrigins:     cfg.Server.CORSOrigins,
		AllowMethods:     []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Authorization", "X-Environment-ID"},
		AllowCredentials: true,
	}))
	r.Use(middleware.RequestLogger(logger))
	r.Use(middleware.PlanSnapshotBudget())

	// Health endpoints (unauthenticated)
	r.GET("/health/live", healthHandler.Live)
	r.GET("/health/ready", healthHandler.Ready)

	// Internal endpoints (called by APISIX, no auth)
	r.POST("/internal/debug-logs", debugLogHandler.ReceiveLogs)
	r.POST("/internal/traces", traceHandler.ReceiveTraces)
	r.POST("/v1/traces", traceHandler.ReceiveTraces) // OTLP HTTP standard path (APISIX sends here)

	// Auth endpoints (unauthenticated)
	auth := r.Group("/api/auth")
	{
		auth.POST("/login", authHandler.Login)
		auth.POST("/refresh", authHandler.Refresh)
		auth.POST("/logout", authHandler.Logout)
		// OAuth (public)
		auth.GET("/oauth/providers", oauthAuthHandler.ListEnabled)
		auth.GET("/oauth/:provider/authorize", oauthAuthHandler.Authorize)
		auth.POST("/oauth/:provider/callback", oauthAuthHandler.Callback)
	}

	// Developer portal: the public catalog and registration, and the developer's own routes
	handler.RegisterPortalRoutes(r, portalHandler, cfg.Auth.JWTSecret)

	// Authenticated endpoints
	// A console session or an API token (automation acting as its owner).
	authOrToken := middleware.RequireAuthOrToken(cfg.Auth.JWTSecret, apiTokenRepo, logger)
	apiTokenHandler := handler.NewAPITokenHandler(apiTokenRepo, auditLogger, logger)
	serviceAccountHandler := handler.NewServiceAccountHandler(repository.NewServiceAccountRepository(pool), apiTokenRepo, auditLogger, logger)

	// The versioned admin API, for automation (api/openapi/v1.yaml).
	apiv1.Mount(r, authOrToken, apiv1.Deps{
		Auth:     authHandler,
		Tokens:   apiTokenHandler,
		Accounts: serviceAccountHandler,
		APIs:     apiDefHandler,
		Plans: handler.NewPlanHandler(service.NewPlanService(repository.NewPlanRepository(pool)), apiDefRepo,
			auditLogger, logger),
		Envs:     envRepo,
		Registry: registry,
		Audit:    auditLogger,
		Logger:   logger,
	})

	api := r.Group("/api", authOrToken, middleware.EnvironmentContext())
	{
		api.GET("/auth/me", authHandler.Me)
		// One's own account takes a person's session, not an API token.
		account := api.Group("/auth", middleware.RequireSession())
		account.PUT("/profile", profileHandler.UpdateProfile)
		account.POST("/profile/password", profileHandler.ChangePassword)
		account.POST("/totp/setup", profileHandler.TOTPSetup)
		account.POST("/totp/enable", profileHandler.TOTPEnable)
		account.POST("/totp/disable", profileHandler.TOTPDisable)
		account.POST("/oauth/:provider/link", oauthAuthHandler.Link)

		// API tokens
		handler.RegisterAPITokenRoutes(api, apiTokenHandler)
		// Service accounts: automation's identities, and their tokens
		handler.RegisterServiceAccountRoutes(api, serviceAccountHandler)
		handler.RegisterServiceAccountConsoleRoutes(api, serviceAccountHandler)

		// Environments
		envs := api.Group("/environments")
		{
			envs.GET("", envHandler.List)
			envs.POST("", middleware.RequirePermission("environments:write"), envHandler.Create)
			envs.GET("/:id", envHandler.Get)
			envs.PUT("/:id", middleware.RequirePermission("environments:write"), envHandler.Update)
			envs.DELETE("/:id", middleware.RequirePermission("environments:write"), envHandler.Delete)
			envs.POST("/:id/set-default", middleware.RequirePermission("environments:write"), envHandler.SetDefault)
			envs.POST("/:id/test-connection", middleware.RequirePermission("environments:write"), envHandler.TestConnection)
			envs.GET("/:id/health", envHandler.GatewayHealth)
			envs.GET("/:id/log-engine", logsHandler.GetEngine)
			envs.PUT("/:id/log-engine", middleware.RequirePermission("environments:write"), logsHandler.PutEngine)
			envs.POST("/:id/log-engine/test", middleware.RequirePermission("environments:write"), logsHandler.TestEngine)
		}

		// Access logs
		api.GET("/logs", middleware.RequirePermission("logs:read"), logsHandler.Search)
		api.GET("/logs/engine", middleware.RequirePermission("logs:read"), logsHandler.CurrentEngine)

		// Dashboard
		api.GET("/dashboard/summary", middleware.RequirePermission("dashboard:read"), dashboardHandler.Summary)

		// Audit
		api.GET("/audit", middleware.RequirePermission("audit:read"), auditHandler.List)

		// Monitoring
		api.GET("/monitoring/upstream-health", middleware.RequirePermission("monitoring:read"), upstreamHealthHandler.GetHealth)

		// Metrics
		api.GET("/metrics/timeseries", middleware.RequirePermission("monitoring:read"), metricsHandler.TimeSeries)
		api.GET("/metrics/summary", middleware.RequirePermission("monitoring:read"), metricsHandler.Summary)
		api.GET("/metrics/top-routes", middleware.RequirePermission("monitoring:read"), metricsHandler.TopRoutes)
		api.GET("/metrics/top-consumers", middleware.RequirePermission("monitoring:read"), metricsHandler.TopConsumers)

		// AI Metrics + Assistant
		ai := api.Group("/ai")
		{
			ai.GET("/metrics/timeseries", middleware.RequirePermission("ai_metrics:read"), aiMetricsHandler.TimeSeries)
			ai.GET("/metrics/summary", middleware.RequirePermission("ai_metrics:read"), aiMetricsHandler.Summary)
			ai.GET("/metrics/top-providers", middleware.RequirePermission("ai_metrics:read"), aiMetricsHandler.TopProviders)
			ai.GET("/metrics/top-models", middleware.RequirePermission("ai_metrics:read"), aiMetricsHandler.TopModels)
			// The interactive assistant has no delegated permission.
			// Keep it session-only without changing AI metrics.
			assistant := ai.Group("", middleware.RequireSession())
			assistant.GET("/status", llmHandler.GetStatus)
			assistant.POST("/chat", llmHandler.Chat)
			assistant.POST("/chat/stream", llmHandler.ChatStream)
			assistant.POST("/generate-api", llmHandler.GenerateAPI)
		}

		// Tracing
		tracing := api.Group("/tracing")
		{
			tracing.GET("/traces", middleware.RequirePermission("monitoring:read"), traceHandler.ListTraces)
			tracing.GET("/traces/:trace_id", middleware.RequirePermission("monitoring:read"), traceHandler.GetTrace)
			tracing.GET("/status", middleware.RequirePermission("monitoring:read"), traceHandler.GetTracingStatus)
			tracing.PUT("/settings", middleware.RequirePermission("settings:write"), traceHandler.UpdateTracingSettings)
		}

		// Debug / Troubleshooting
		debug := api.Group("/debug")
		{
			debug.GET("/logs", middleware.RequirePermission("monitoring:read"), debugLogHandler.ListLogs)
			debug.GET("/logs/stream", middleware.RequirePermission("monitoring:read"), debugLogHandler.StreamLogs)
			debug.GET("/logs/:id", middleware.RequirePermission("monitoring:read"), debugLogHandler.GetLog)
			debug.POST("/toggle/:route_id", middleware.RequirePermission("monitoring:write"), debugLogHandler.ToggleDebug)
			debug.GET("/status/:route_id", middleware.RequirePermission("monitoring:read"), debugLogHandler.DebugStatus)
			debug.POST("/toggle-api/:api_id", middleware.RequirePermission("monitoring:write"), debugLogHandler.ToggleApiDebug)
			debug.PATCH("/capture-api/:api_id", middleware.RequirePermission("monitoring:write"), debugLogHandler.UpdateApiCaptureOptions)
			debug.GET("/status-api/:api_id", middleware.RequirePermission("monitoring:read"), debugLogHandler.ApiDebugStatus)
			debug.GET("/active-routes", middleware.RequirePermission("monitoring:read"), debugLogHandler.DebugActiveRoutes)
		}

		// APISIX Resources
		registerResourceRoutes(api, "apisix/routes", routeHandler, "routes")
		registerResourceRoutes(api, "apisix/services", serviceHandler, "services")
		registerResourceRoutes(api, "apisix/upstreams", upstreamHandler, "upstreams")
		registerResourceRoutes(api, "apisix/consumers", consumerHandler, "consumers")
		registerResourceRoutes(api, "apisix/consumer-groups", consumerGroupHandler, "consumers")
		registerResourceRoutes(api, "apisix/ssls", sslHandler, "ssl")
		registerResourceRoutes(api, "apisix/global-rules", globalRuleHandler, "global_rules")
		registerResourceRoutes(api, "apisix/plugin-configs", pluginConfigHandler, "plugins")
		registerResourceRoutes(api, "apisix/plugin-metadata", pluginMetadataHandler, "plugins")
		registerResourceRoutes(api, "apisix/stream-routes", streamRouteHandler, "stream_routes")
		registerResourceRoutes(api, "apisix/secrets", apisixSecretHandler, "secrets")
		registerResourceRoutes(api, "apisix/protos", protoHandler, "protos")

		// Data planes: anyone who sees monitoring sees them; revoking is an admin's.
		api.GET("/data-planes", middleware.RequirePermission("monitoring:read"), dataPlaneHandler.List)
		api.GET("/data-planes/capabilities", middleware.RequirePermission("monitoring:read"), dataPlaneHandler.Capabilities)
		api.POST("/data-planes/:name/revoke", middleware.RequirePermission("settings:write"), dataPlaneHandler.Revoke)
		api.GET("/geoip", middleware.RequirePermission("settings:read"), geoipHandler.Get)
		api.PUT("/geoip", middleware.RequirePermission("settings:write"), geoipHandler.Update)
		api.POST("/geoip/refresh", middleware.RequirePermission("settings:write"), geoipHandler.Refresh)

		// Platform flows run around every route, like global rules: same permissions.
		flows := api.Group("/platform-flows")
		{
			flows.GET("", middleware.RequirePermission("global_rules:read"), platformFlowHandler.List)
			flows.GET("/:id", middleware.RequirePermission("global_rules:read"), platformFlowHandler.Get)
			flows.POST("", middleware.RequirePermission("global_rules:write"), platformFlowHandler.Create)
			flows.PUT("/:id", middleware.RequirePermission("global_rules:write"), platformFlowHandler.Update)
			flows.DELETE("/:id", middleware.RequirePermission("global_rules:write"), platformFlowHandler.Delete)
		}
		wafProfiles := api.Group("/waf-profiles")
		{
			wafProfiles.GET("", middleware.RequirePermission("global_rules:read"), wafProfileHandler.List)
			wafProfiles.GET("/:id", middleware.RequirePermission("global_rules:read"), wafProfileHandler.Get)
			wafProfiles.POST("", middleware.RequirePermission("global_rules:write"), wafProfileHandler.Create)
			wafProfiles.PUT("/:id", middleware.RequirePermission("global_rules:write"), wafProfileHandler.Update)
			wafProfiles.DELETE("/:id", middleware.RequirePermission("global_rules:write"), wafProfileHandler.Delete)
		}
		lists := api.Group("/lists")
		{
			lists.GET("", middleware.RequirePermission("global_rules:read"), listHandler.List)
			lists.GET("/:id", middleware.RequirePermission("global_rules:read"), listHandler.Get)
			lists.POST("", middleware.RequirePermission("global_rules:write"), listHandler.Create)
			lists.PUT("/:id", middleware.RequirePermission("global_rules:write"), listHandler.Update)
			lists.DELETE("/:id", middleware.RequirePermission("global_rules:write"), listHandler.Delete)
		}

		// Plugins
		api.GET("/apisix/plugins", middleware.RequirePermission("plugins:read"), pluginHandler.ListPlugins)
		api.GET("/apisix/plugins/:name", middleware.RequirePermission("plugins:read"), pluginHandler.GetPluginSchema)
		api.PUT("/apisix/plugins/reload", middleware.RequirePermission("plugins:write"), pluginHandler.ReloadPlugins)

		// API Definitions (draft/deploy workflow)
		apis := api.Group("/apis")
		{
			apis.GET("", middleware.RequirePermission("apis:read"), apiDefHandler.List)
			apis.GET("/:id", middleware.RequirePermission("apis:read"), apiDefHandler.Get)
			apis.POST("", middleware.RequirePermission("apis:write"), apiDefHandler.Create)
			apis.PUT("/:id", middleware.RequirePermission("apis:write"), apiDefHandler.Update)
			apis.POST("/:id/deploy", middleware.RequirePermission("apis:write"), apiDefHandler.Deploy)
			apis.DELETE("/:id", middleware.RequirePermission("apis:write"), apiDefHandler.Delete)
			// Versioning
			apis.POST("/:id/clone", middleware.RequirePermission("apis:write"), apiDefHandler.Clone)
			apis.GET("/:id/versions", middleware.RequirePermission("apis:read"), apiDefHandler.GetVersions)
			// Lifecycle
			apis.POST("/:id/deprecate", middleware.RequirePermission("apis:write"), apiDefHandler.Deprecate)
			apis.POST("/:id/retire", middleware.RequirePermission("apis:write"), apiDefHandler.Retire)
			apis.POST("/:id/undeprecate", middleware.RequirePermission("apis:write"), apiDefHandler.Undeprecate)
			// Portal settings
			apis.GET("/:id/portal", middleware.RequirePermission("apis:read"), portalHandler.GetPortalSettings)
			apis.PATCH("/:id/portal", middleware.RequirePermission("apis:write"), portalHandler.UpdatePortalSettings)
			// Deployments & Diff
			apis.GET("/:id/deployments", middleware.RequirePermission("apis:read"), apiDefHandler.ListDeployments)
			apis.GET("/:id/diff", middleware.RequirePermission("apis:read"), apiDefHandler.DiffBetweenEnvs)
			// Per-API monitoring
			apis.GET("/:id/health", middleware.RequirePermission("monitoring:read"), upstreamHealthHandler.GetHealthForAPI)
		}

		// Promotions
		promotions := api.Group("/promotions")
		{
			promotions.GET("", middleware.RequirePermission("apis:read"), promotionHandler.List)
			promotions.POST("", middleware.RequirePermission("apis:write"), promotionHandler.Create)
			promotions.GET("/:id", middleware.RequirePermission("apis:read"), promotionHandler.Get)
			promotions.POST("/:id/review", middleware.RequirePermission("apis:write"), promotionHandler.Review)
			promotions.POST("/:id/execute", middleware.RequirePermission("apis:write"), promotionHandler.Execute)
			promotions.POST("/:id/rollback", middleware.RequirePermission("apis:write"), promotionHandler.Rollback)
		}

		// Subscriptions
		subscriptions := api.Group("/subscriptions")
		{
			subscriptions.GET("", middleware.RequirePermission("consumers:read"), subscriptionHandler.List)
			subscriptions.GET("/:id", middleware.RequirePermission("consumers:read"), subscriptionHandler.Get)
			subscriptions.POST("", middleware.RequirePermission("consumers:write"), subscriptionHandler.Create)
			subscriptions.POST("/:id/review", middleware.RequirePermission("consumers:write"), subscriptionHandler.Review)
			subscriptions.POST("/:id/suspend", middleware.RequirePermission("consumers:write"), subscriptionHandler.Suspend)
			subscriptions.POST("/:id/reactivate", middleware.RequirePermission("consumers:write"), subscriptionHandler.Reactivate)
			subscriptions.POST("/:id/revoke", middleware.RequirePermission("consumers:write"), subscriptionHandler.Revoke)
		}

		// Users
		users := api.Group("/users")
		{
			users.GET("", middleware.RequirePermission("users:read"), userHandler.List)
			users.GET("/:id", middleware.RequirePermission("users:read"), userHandler.Get)
			users.POST("", middleware.RequirePermission("users:write"), userHandler.Create)
			users.PUT("/:id", middleware.RequirePermission("users:write"), userHandler.Update)
			users.POST("/:id/reset-password", middleware.RequirePermission("users:write"), userHandler.ResetPassword)
			users.DELETE("/:id", middleware.RequirePermission("users:write"), userHandler.Delete)
		}

		// Roles
		roles := api.Group("/roles")
		{
			roles.GET("", middleware.RequirePermission("users:read"), roleHandler.List)
			roles.GET("/:id", middleware.RequirePermission("users:read"), roleHandler.Get)
			roles.POST("", middleware.RequirePermission("users:write"), roleHandler.Create)
			roles.PUT("/:id", middleware.RequirePermission("users:write"), roleHandler.Update)
			roles.DELETE("/:id", middleware.RequirePermission("users:write"), roleHandler.Delete)
		}

		// LLM Provider Configuration
		llmConfigs := api.Group("/settings/llm-configs")
		{
			llmConfigs.GET("", middleware.RequirePermission("settings:read"), llmHandler.ListConfigs)
			llmConfigs.GET("/usage", middleware.RequirePermission("settings:read"), llmHandler.GetUsageSummary)
			llmConfigs.PUT("/:provider", middleware.RequirePermission("settings:write"), llmHandler.UpsertConfig)
			llmConfigs.DELETE("/:provider", middleware.RequirePermission("settings:write"), llmHandler.DeleteConfig)
		}

		// System Settings
		sysSettings := api.Group("/settings")
		{
			sysSettings.GET("/:key", middleware.RequirePermission("settings:read"), settingsHandler.Get)
			sysSettings.PUT("/:key", middleware.RequirePermission("settings:write"), settingsHandler.Update)

			// Analytics backend
			sysSettings.POST("/clickhouse/test", middleware.RequirePermission("settings:write"), analyticsHandler.TestClickHouse)
			sysSettings.POST("/elasticsearch/test", middleware.RequirePermission("settings:write"), analyticsHandler.TestElasticsearch)
			sysSettings.POST("/prometheus/test", middleware.RequirePermission("settings:write"), analyticsHandler.TestPrometheus)
			sysSettings.POST("/analytics-backend/switch", middleware.RequirePermission("settings:write"), analyticsHandler.SwitchBackend)
			sysSettings.POST("/trace-backend/switch", middleware.RequirePermission("settings:write"), analyticsHandler.SwitchTraceBackend)
			sysSettings.POST("/metrics-backend/switch", middleware.RequirePermission("settings:write"), analyticsHandler.SwitchMetricsBackend)
			sysSettings.GET("/analytics-backend/status", middleware.RequirePermission("settings:read"), analyticsHandler.GetStatus)
		}

		// Backup & Restore
		backup := api.Group("/backup")
		{
			backup.POST("/configure", middleware.RequirePermission("settings:write"), backupHandler.Configure)
			backup.GET("/config", middleware.RequirePermission("settings:read"), backupHandler.GetConfig)
			backup.POST("/test-connection", middleware.RequirePermission("settings:write"), backupHandler.TestConnection)
			backup.POST("/create", middleware.RequirePermission("settings:write"), backupHandler.Create)
			backup.GET("/history", middleware.RequirePermission("settings:read"), backupHandler.History)
			backup.POST("/restore", middleware.RequirePermission("settings:write"), backupHandler.Restore)
			backup.GET("/restore/:sha/preview", middleware.RequirePermission("settings:read"), backupHandler.PreviewRestore)
		}

		// OAuth Providers (admin)
		oauthAdmin := api.Group("/oauth/providers")
		{
			oauthAdmin.GET("", middleware.RequirePermission("settings:read"), oauthProviderHandler.List)
			oauthAdmin.GET("/:id", middleware.RequirePermission("settings:read"), oauthProviderHandler.Get)
			oauthAdmin.POST("", middleware.RequirePermission("settings:write"), oauthProviderHandler.Create)
			oauthAdmin.PUT("/:id", middleware.RequirePermission("settings:write"), oauthProviderHandler.Update)
			oauthAdmin.DELETE("/:id", middleware.RequirePermission("settings:write"), oauthProviderHandler.Delete)
		}

		// Local Secrets vault
		secrets := api.Group("/secrets")
		{
			secrets.GET("", middleware.RequirePermission("secrets:read"), secretHandler.ListSecrets)
			secrets.GET("/:id", middleware.RequirePermission("secrets:read"), secretHandler.GetSecret)
			secrets.POST("", middleware.RequirePermission("secrets:write"), secretHandler.CreateSecret)
			secrets.PUT("/:id", middleware.RequirePermission("secrets:write"), secretHandler.UpdateSecret)
			secrets.DELETE("/:id", middleware.RequirePermission("secrets:write"), secretHandler.DeleteSecret)
		}

		// Alerts
		alerts := api.Group("/alerts")
		{
			alerts.GET("/rules", middleware.RequirePermission("monitoring:read"), alertHandler.ListRules)
			alerts.GET("/rules/:id", middleware.RequirePermission("monitoring:read"), alertHandler.GetRule)
			alerts.POST("/rules", middleware.RequirePermission("monitoring:write"), alertHandler.CreateRule)
			alerts.PUT("/rules/:id", middleware.RequirePermission("monitoring:write"), alertHandler.UpdateRule)
			alerts.DELETE("/rules/:id", middleware.RequirePermission("monitoring:write"), alertHandler.DeleteRule)
			alerts.POST("/rules/:id/ack", middleware.RequirePermission("monitoring:write"), alertHandler.AcknowledgeRule)
			alerts.GET("/events", middleware.RequirePermission("monitoring:read"), alertHandler.ListEvents)
			alerts.GET("/firing-count", middleware.RequirePermission("monitoring:read"), alertHandler.CountFiring)
		}

		// Reports
		reports := api.Group("/reports")
		{
			reports.GET("/usage/csv", middleware.RequirePermission("monitoring:read"), reportHandler.UsageCSV)
			reports.GET("/consumers/csv", middleware.RequirePermission("monitoring:read"), reportHandler.ConsumerCSV)
			reports.GET("/timeseries/csv", middleware.RequirePermission("monitoring:read"), reportHandler.TimeSeriesCSV)
		}

		// Notification Contacts
		contacts := api.Group("/notification-contacts")
		{
			contacts.GET("", middleware.RequirePermission("monitoring:read"), notifContactHandler.List)
			contacts.GET("/:id", middleware.RequirePermission("monitoring:read"), notifContactHandler.Get)
			contacts.POST("", middleware.RequirePermission("monitoring:write"), notifContactHandler.Create)
			contacts.PUT("/:id", middleware.RequirePermission("monitoring:write"), notifContactHandler.Update)
			contacts.DELETE("/:id", middleware.RequirePermission("monitoring:write"), notifContactHandler.Delete)
			contacts.POST("/:id/test", middleware.RequirePermission("monitoring:write"), notifContactHandler.TestContact)
		}

		// Testing: Test Suites
		testSuites := api.Group("/testing/suites")
		{
			testSuites.GET("", middleware.RequirePermission("testing:read"), testSuiteHandler.List)
			testSuites.GET("/:id", middleware.RequirePermission("testing:read"), testSuiteHandler.Get)
			testSuites.POST("", middleware.RequirePermission("testing:write"), testSuiteHandler.Create)
			testSuites.PUT("/:id", middleware.RequirePermission("testing:write"), testSuiteHandler.Update)
			testSuites.DELETE("/:id", middleware.RequirePermission("testing:write"), testSuiteHandler.Delete)
			testSuites.POST("/:id/run", middleware.RequirePermission("testing:write"), testSuiteHandler.Run)
		}

		// Testing: Test Runs
		testRuns := api.Group("/testing/runs")
		{
			testRuns.GET("", middleware.RequirePermission("testing:read"), testRunHandler.ListBySuite)
			testRuns.GET("/:id", middleware.RequirePermission("testing:read"), testRunHandler.Get)
		}

		// Testing: Synthetic Monitors
		monitors := api.Group("/testing/monitors")
		{
			monitors.GET("", middleware.RequirePermission("testing:read"), syntheticMonitorHandler.List)
			monitors.GET("/:id", middleware.RequirePermission("testing:read"), syntheticMonitorHandler.Get)
			monitors.POST("", middleware.RequirePermission("testing:write"), syntheticMonitorHandler.Create)
			monitors.PUT("/:id", middleware.RequirePermission("testing:write"), syntheticMonitorHandler.Update)
			monitors.PATCH("/:id", middleware.RequirePermission("testing:write"), syntheticMonitorHandler.Update)
			monitors.DELETE("/:id", middleware.RequirePermission("testing:write"), syntheticMonitorHandler.Delete)
		}

		// Testing: SLA Definitions
		slas := api.Group("/testing/sla")
		{
			slas.GET("", middleware.RequirePermission("testing:read"), slaHandler.List)
			slas.GET("/:id", middleware.RequirePermission("testing:read"), slaHandler.Get)
			slas.POST("", middleware.RequirePermission("testing:write"), slaHandler.Create)
			slas.PUT("/:id", middleware.RequirePermission("testing:write"), slaHandler.Update)
			slas.DELETE("/:id", middleware.RequirePermission("testing:write"), slaHandler.Delete)
		}

		// Service Mesh
		mesh := api.Group("/mesh")
		{
			mesh.GET("/overview", middleware.RequirePermission("monitoring:read"), meshHandler.GetOverview)
			mesh.GET("/services", middleware.RequirePermission("monitoring:read"), meshHandler.ListServices)
			mesh.GET("/services/:id", middleware.RequirePermission("monitoring:read"), meshHandler.GetService)
			mesh.GET("/topology", middleware.RequirePermission("monitoring:read"), meshHandler.GetTopology)
			mesh.GET("/discovery-status", middleware.RequirePermission("monitoring:read"), meshHandler.GetDiscoveryStatus)
		}

		// Kafka Event Gateway
		kafka := api.Group("/kafka")
		{
			kafka.GET("/connections", middleware.RequirePermission("kafka:read"), kafkaHandler.ListConnections)
			kafka.GET("/connections/:id", middleware.RequirePermission("kafka:read"), kafkaHandler.GetConnection)
			kafka.POST("/connections", middleware.RequirePermission("kafka:write"), kafkaHandler.CreateConnection)
			kafka.PUT("/connections/:id", middleware.RequirePermission("kafka:write"), kafkaHandler.UpdateConnection)
			kafka.DELETE("/connections/:id", middleware.RequirePermission("kafka:write"), kafkaHandler.DeleteConnection)
			kafka.GET("/:connectionId/topics", middleware.RequirePermission("kafka:read"), kafkaHandler.ListTopics)
			kafka.GET("/:connectionId/topics/:topicName", middleware.RequirePermission("kafka:read"), kafkaHandler.GetTopic)
			kafka.POST("/:connectionId/topics/:topicName/produce", middleware.RequirePermission("kafka:write"), kafkaHandler.ProduceMessage)
			kafka.POST("/:connectionId/topics/:topicName/consume", middleware.RequirePermission("kafka:read"), kafkaHandler.ConsumeMessages)

			// Event APIs
			eventApis := kafka.Group("/event-apis")
			{
				eventApis.GET("", middleware.RequirePermission("kafka:read"), eventApiHandler.List)
				eventApis.GET("/:id", middleware.RequirePermission("kafka:read"), eventApiHandler.Get)
				eventApis.POST("", middleware.RequirePermission("kafka:write"), eventApiHandler.Create)
				eventApis.PUT("/:id", middleware.RequirePermission("kafka:write"), eventApiHandler.Update)
				eventApis.DELETE("/:id", middleware.RequirePermission("kafka:write"), eventApiHandler.Delete)
				eventApis.POST("/:id/deploy", middleware.RequirePermission("kafka:write"), eventApiHandler.Deploy)
				eventApis.POST("/:id/undeploy", middleware.RequirePermission("kafka:write"), eventApiHandler.Undeploy)

				// Webhook subscriptions
				eventApis.GET("/:id/webhooks", middleware.RequirePermission("kafka:read"), webhookHandler.List)
				eventApis.GET("/:id/webhooks/:whId", middleware.RequirePermission("kafka:read"), webhookHandler.Get)
				eventApis.POST("/:id/webhooks", middleware.RequirePermission("kafka:write"), webhookHandler.Create)
				eventApis.PUT("/:id/webhooks/:whId", middleware.RequirePermission("kafka:write"), webhookHandler.Update)
				eventApis.DELETE("/:id/webhooks/:whId", middleware.RequirePermission("kafka:write"), webhookHandler.Delete)
				eventApis.GET("/:id/webhooks/:whId/deliveries", middleware.RequirePermission("kafka:read"), webhookHandler.ListDeliveries)
				eventApis.POST("/:id/webhooks/:whId/reset-circuit", middleware.RequirePermission("kafka:write"), webhookHandler.ResetCircuitBreaker)
				eventApis.POST("/:id/webhooks/:whId/deliveries/:dlvId/retry", middleware.RequirePermission("kafka:write"), webhookHandler.RetryDelivery)

				// Event Gateway Metrics
				eventApis.GET("/:id/metrics", middleware.RequirePermission("kafka:read"), egMetricsHandler.TimeSeries)
				eventApis.GET("/:id/metrics/summary", middleware.RequirePermission("kafka:read"), egMetricsHandler.Summary)

				// Consumer Groups (proxy to Event Gateway)
				eventApis.GET("/:id/consumer-groups", middleware.RequirePermission("kafka:read"), cgHandler.List)
				eventApis.GET("/:id/consumer-groups/:groupId", middleware.RequirePermission("kafka:read"), cgHandler.Describe)
				eventApis.POST("/:id/consumer-groups/:groupId/reset", middleware.RequirePermission("kafka:write"), cgHandler.ResetOffsets)

				// Event Schemas
				eventApis.GET("/:id/schemas", middleware.RequirePermission("kafka:read"), eventSchemaHandler.List)
				eventApis.GET("/:id/schemas/:version", middleware.RequirePermission("kafka:read"), eventSchemaHandler.GetVersion)
				eventApis.POST("/:id/schemas", middleware.RequirePermission("kafka:write"), eventSchemaHandler.Create)
				eventApis.DELETE("/:id/schemas/:version", middleware.RequirePermission("kafka:write"), eventSchemaHandler.Deactivate)

				// Access Control (per-topic permissions)
				eventApis.GET("/:id/permissions", middleware.RequirePermission("kafka:read"), permHandler.List)
				eventApis.POST("/:id/permissions", middleware.RequirePermission("kafka:write"), permHandler.Upsert)
				eventApis.DELETE("/:id/permissions/:permId", middleware.RequirePermission("kafka:write"), permHandler.Delete)
			}
		}

		// Secret managers of the gateway (Vault, AWS, GCP): the `secrets`
		// resource that resolves $secret:// references in policies and
		// certificates, recorded for the control plane like any other.
		gatewaySecretManagers := handler.NewGatewaySecretManagerHandler(registry, auditLogger)
		managers := api.Group("/secret-managers")
		{
			managers.GET("", middleware.RequirePermission("secrets:read"), gatewaySecretManagers.List)
			managers.POST("/:type/:name", middleware.RequirePermission("secrets:write"), gatewaySecretManagers.Create)
			managers.PUT("/:type/:name", middleware.RequirePermission("secrets:write"), gatewaySecretManagers.Save)
			managers.DELETE("/:type/:name", middleware.RequirePermission("secrets:write"), gatewaySecretManagers.Delete)
		}
	}

	// Ensure platform-level global rules (best-effort, non-blocking); on the
	// FuseOne Gateway, global rules left from before are platform flows first
	go func() {
		convertGlobalRules(context.Background(), envRepo, gatewayConfigRepo, logger)
		if err := systemPolicies.EnsureSystemGlobalRules(context.Background()); err != nil {
			logger.Warn("system policies init failed", zap.Error(err))
		}
	}()

	// Start metrics scraper and rollup (background)
	var bgCancel context.CancelFunc
	var bgCtx context.Context
	bgCtx, bgCancel = context.WithCancel(context.Background())

	go routeResolver.Run(bgCtx, time.Minute)
	// plans of subscriptions no longer active whose release failed
	subscriptionService.StartReleaseRetries(bgCtx, time.Minute)

	if cfg.Metrics.Enabled {

		// The built-in scraper/rollup run while the metrics backend is not
		// external (Prometheus/VM scrape the gateway themselves), switches
		// made in the console included: each start is a fresh scraper.
		collection := service.NewMetricsCollection(bgCtx, func(ctx context.Context) {
			logger.Info("metrics scraper/rollup started",
				zap.String("type", string(analyticsProxy.CurrentMetricsType())))
			go service.NewMetricsRollup(analyticsProxy, &cfg.Metrics, logger).Start(ctx)
			scraper := service.NewMetricsScraper(&cfg.Metrics, analyticsProxy, nil, logger)
			scraper.UseResolver(routeResolver)
			scraper.Start(ctx)
		})
		analyticsProxy.OnMetricsSwitch(collection.Set)
		collection.Set(analyticsProxy.IsExternalMetrics())

		// AI token metrics scraper (shares same Prometheus endpoint)
		aiScraper := service.NewAIMetricsScraper(&cfg.Metrics, aiMetricsRepo, settingsRepo, routeResolver, logger)
		go aiScraper.Start(bgCtx)
		go aiScraper.StartRollup(bgCtx)
	}

	// The analytics backends switched on another instance of the API (or
	// that could not be connected at start) are followed: notified by
	// Postgres, and reconciled every 30s besides. After the metrics
	// collection follows the switches, so it is told of these too.
	go service.FollowSettings(bgCtx, cfg.Database.DSN(),
		map[string]func(context.Context){
			"analytics_backend": analyticsHandler.Reconcile,
			// the tracing setting changed on another instance
			"tracing": systemPolicies.Reload,
		},
		30*time.Second, logger, nil)

	// Start alert evaluator (background)
	if cfg.Alerts.Enabled {
		alertEvaluator := service.NewAlertEvaluator(alertRepo, analyticsProxy, aiMetricsRepo, alertNotifier, logger, cfg.Alerts.EvalIntervalSec)
		go alertEvaluator.Start(bgCtx)
	}

	// Start synthetic runner (background)
	if cfg.Testing.SyntheticEnabled {
		syntheticRunner := service.NewSyntheticRunner(syntheticMonitorRepo, testSuiteRepo, testRunRepo, notifContactRepo, testExecutor, alertNotifier, logger, cfg.Testing.SyntheticIntervalSec)
		go syntheticRunner.Start(bgCtx)
	}

	// Start SLA evaluator (background)
	if cfg.Testing.SLAEnabled {
		slaEvaluator := service.NewSLAEvaluator(slaRepo, analyticsProxy, logger, cfg.Testing.SLAIntervalSec)
		go slaEvaluator.Start(bgCtx)
	}

	// Start trace collector and cleanup (background), whatever the config
	// file says: the persisted setting, at start or changed later on any
	// instance, can turn tracing on, and the traces sent then are stored.
	go traceCollector.Start(bgCtx)
	traceCleanup := service.NewTraceCleanup(analyticsProxy, &cfg.Tracing, logger)
	traceCleanup.Follow(systemPolicies.Current)
	go traceCleanup.Start(bgCtx)

	// Start debug log cleanup (background)
	if cfg.Debug.Enabled {
		debugCleanup := service.NewDebugCleanup(debugLogRepo, &cfg.Debug, logger)
		go debugCleanup.Start(bgCtx)
	}

	// Start test run cleanup (background) — default 7 days retention
	{
		retentionDays := cfg.Testing.RunRetentionDays
		if retentionDays <= 0 {
			retentionDays = 7
		}
		testRunCleanup := service.NewTestRunCleanup(testRunRepo, retentionDays, logger)
		go testRunCleanup.Start(bgCtx)
	}

	// Start server
	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 5 * time.Minute, // SSE/streaming endpoints need longer writes
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		logger.Info("server starting", zap.Int("port", cfg.Server.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server error", zap.Error(err))
		}
	}()

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("shutting down server...")
	bgCancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Fatal("server forced shutdown", zap.Error(err))
	}

	logger.Info("server stopped")
}

func registerResourceRoutes(group *gin.RouterGroup, path string, h *handler.APISIXResourceHandler, permBase string) {
	g := group.Group("/" + path)
	{
		g.GET("", middleware.RequirePermission(permBase+":read"), h.List)
		g.GET("/:id", middleware.RequirePermission(permBase+":read"), h.Get)
		g.POST("", middleware.RequirePermission(permBase+":write"), h.Create)
		g.PUT("/:id", middleware.RequirePermission(permBase+":write"), h.Update)
		g.PATCH("/:id", middleware.RequirePermission(permBase+":write"), h.Patch)
		g.DELETE("/:id", middleware.RequirePermission(permBase+":write"), h.Delete)
	}
}

// sealStoredSecretCredentials seals the secret manager credentials recorded
// in clear before they were sealed. A failure is logged: the managers keep
// working, in clear, until the next start.
func sealStoredSecretCredentials(ctx context.Context, envs *repository.EnvironmentRepository,
	store service.AdminStore, sealer *sealing.Sealer, logger *zap.Logger) {
	list, err := envs.List(ctx)
	if err != nil {
		logger.Error("sealing stored secret manager credentials: listing environments", zap.Error(err))
		return
	}
	ids := make([]uuid.UUID, 0, len(list))
	for _, e := range list {
		ids = append(ids, e.ID)
	}
	n, err := service.SealStoredSecretCredentials(ctx, store, ids, sealer)
	if err != nil {
		logger.Error("sealing stored secret manager credentials", zap.Int("sealed", n), zap.Error(err))
		return
	}
	if n > 0 {
		logger.Info("sealed the credentials of secret managers stored in clear", zap.Int("managers", n))
	}
}

// sealStoredEventSecrets seals the broker credentials and webhook secrets
// recorded in clear. A failure is logged: they keep working, in clear,
// until the next start.
func sealStoredEventSecrets(ctx context.Context, pool *pgxpool.Pool, sealer *sealing.Sealer, logger *zap.Logger) {
	n, err := repository.SealStoredEventSecrets(ctx, pool, sealer)
	if err != nil {
		logger.Error("sealing stored broker credentials and webhook secrets", zap.Int("sealed", n), zap.Error(err))
		return
	}
	if n > 0 {
		logger.Info("sealed broker credentials and webhook secrets stored in clear", zap.Int("rows", n))
	}
}

// convertGlobalRules makes the global rules of every environment platform
// flows (service.ConvertGlobalRules): those recorded while an environment
// was on APISIX.
func convertGlobalRules(ctx context.Context, envs *repository.EnvironmentRepository,
	store service.FlowBatcher, logger *zap.Logger) {
	list, err := envs.List(ctx)
	if err != nil {
		logger.Error("converting global rules to platform flows: listing environments", zap.Error(err))
		return
	}
	for _, e := range list {
		n, err := service.ConvertGlobalRules(ctx, store, e.ID)
		if err != nil {
			logger.Error("converting global rules to platform flows", zap.String("environment", e.Slug), zap.Error(err))
			continue
		}
		if n > 0 {
			logger.Info("global rules are platform flows now", zap.String("environment", e.Slug), zap.Int("rules", n))
		}
	}
}
