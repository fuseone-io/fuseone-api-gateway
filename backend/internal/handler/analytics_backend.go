// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// AnalyticsBackendSettings is the JSON shape stored in system_settings.
// Supports both legacy single-backend format and new split format.
type AnalyticsBackendSettings struct {
	// Legacy format (switches both)
	Type          string                     `json:"type,omitempty"`
	ClickHouse    *ClickHouseSettingsPayload `json:"clickhouse,omitempty"`
	Elasticsearch *ESSettingsPayload         `json:"elasticsearch,omitempty"`

	// New split format
	TraceBackend   *BackendConfig `json:"trace_backend,omitempty"`
	MetricsBackend *BackendConfig `json:"metrics_backend,omitempty"`
}

// BackendConfig represents configuration for a single backend (trace or metrics).
type BackendConfig struct {
	Type          string                     `json:"type"`
	ClickHouse    *ClickHouseSettingsPayload `json:"clickhouse,omitempty"`
	Elasticsearch *ESSettingsPayload         `json:"elasticsearch,omitempty"`
	Prometheus    *PrometheusSettingsPayload `json:"prometheus,omitempty"`
}

type ClickHouseSettingsPayload struct {
	Addr     string `json:"addr"`
	Database string `json:"database"`
	User     string `json:"user"`
	Password string `json:"password"`
}

type ESSettingsPayload struct {
	Addresses   []string `json:"addresses"`
	Username    string   `json:"username"`
	Password    string   `json:"password"`
	APIKey      string   `json:"api_key"`
	IndexPrefix string   `json:"index_prefix"`
}

type PrometheusSettingsPayload struct {
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type AnalyticsBackendHandler struct {
	proxy         *repository.AnalyticsProxy
	settings      *repository.SettingsRepository
	routeResolver repository.RouteIDResolver
	sealer        *sealing.Sealer
	// one switch at a time: each reads, stores and applies the settings
	mu      sync.Mutex
	auditor *middleware.AuditLogger
	logger  *zap.Logger
}

func NewAnalyticsBackendHandler(
	proxy *repository.AnalyticsProxy,
	settings *repository.SettingsRepository,
	auditor *middleware.AuditLogger,
	logger *zap.Logger,
) *AnalyticsBackendHandler {
	return &AnalyticsBackendHandler{
		proxy:    proxy,
		settings: settings,
		auditor:  auditor,
		logger:   logger,
	}
}

// SetSealer seals the backends' credentials where they are stored (nil:
// none is stored).
func (h *AnalyticsBackendHandler) SetSealer(s *sealing.Sealer) {
	h.sealer = s
}

// load is the stored settings (empty when none) and their raw value, to
// put back when a switch fails; an error when they cannot be read, so
// that nothing is written over them.
func (h *AnalyticsBackendHandler) load(ctx context.Context) (AnalyticsBackendSettings, json.RawMessage, error) {
	var existing AnalyticsBackendSettings
	raw, err := h.settings.Get(ctx, "analytics_backend")
	if err != nil {
		return existing, nil, err
	}
	if raw != nil {
		if err := json.Unmarshal(raw, &existing); err != nil {
			return existing, raw, fmt.Errorf("reading the stored analytics backend: %w", err)
		}
		return existing, raw, nil
	}
	// the oldest format: a ClickHouse setting of its own
	legacy, err := h.settings.Get(ctx, "clickhouse")
	if err != nil {
		return existing, nil, err
	}
	var ch struct {
		Enabled  bool   `json:"enabled"`
		Addr     string `json:"addr"`
		Database string `json:"database"`
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if legacy != nil && json.Unmarshal(legacy, &ch) == nil && ch.Enabled {
		existing.Type = "clickhouse"
		existing.ClickHouse = &ClickHouseSettingsPayload{Addr: ch.Addr, Database: ch.Database, User: ch.User, Password: ch.Password}
	}
	return existing, nil, nil
}

// slots is the stored trace and metrics backends, the legacy single
// backend standing for both where a slot is not stored (nil: none).
func slots(s AnalyticsBackendSettings) (trace, metrics *BackendConfig) {
	trace, metrics = s.TraceBackend, s.MetricsBackend
	if legacy := legacyConfig(s); legacy != nil {
		if trace == nil {
			trace = copyConfig(legacy)
		}
		if metrics == nil {
			metrics = copyConfig(legacy)
		}
	}
	return trace, metrics
}

// resolve is req with the secrets it leaves empty taken from the saved
// backends on the same connection (the first of saved, the one edited,
// preferred), and only the authentication its mode uses: what a
// connection test and a switch both connect with. Its secrets may be
// sealed.
func resolve(req *BackendConfig, saved ...*BackendConfig) *BackendConfig {
	out := copyConfig(req)
	// a secret filled is not filled again: the first saved one wins
	for _, slot := range saved {
		keepStored(out, slot)
	}
	// Elasticsearch takes an API key or a user and password: a key given
	// (or kept) is the mode, the user left in the form is not stored
	if es := out.Elasticsearch; es != nil && es.APIKey != "" {
		es.Username, es.Password = "", ""
	}
	return out
}

// prepare is req resolved against saved, to connect with (opened) and to
// store (sealed).
func (h *AnalyticsBackendHandler) prepare(req *BackendConfig, saved ...*BackendConfig) (plain, sealed *BackendConfig, err error) {
	resolved := resolve(req, saved...)
	if sealed, err = sealConfig(h.sealer, resolved); err != nil {
		return nil, nil, err
	}
	if plain, err = openConfig(h.sealer, resolved); err != nil {
		return nil, nil, err
	}
	return plain, sealed, nil
}

// withSaved is cfg (a connection being tested) resolved, opened, against
// the saved backends: the same credentials a switch would take.
func (h *AnalyticsBackendHandler) withSaved(ctx context.Context, cfg *BackendConfig) (*BackendConfig, error) {
	stored, _, err := h.load(ctx)
	if err != nil {
		return nil, err
	}
	trace, metrics := slots(stored)
	return openConfig(h.sealer, resolve(cfg, trace, metrics))
}

// connectError is err, connecting with cfg, saying when a user was given
// with no password, given or saved for that connection.
func connectError(cfg *BackendConfig, err error) error {
	if cfg == nil || err == nil {
		return err
	}
	missing := false
	if ch := cfg.ClickHouse; ch != nil && ch.User != "" && ch.Password == "" {
		missing = true
	}
	if es := cfg.Elasticsearch; es != nil && es.Username != "" && es.Password == "" && es.APIKey == "" {
		missing = true
	}
	if p := cfg.Prometheus; p != nil && p.Username != "" && p.Password == "" {
		missing = true
	}
	if missing {
		return fmt.Errorf("%w (no saved password for this address and user: enter it)", err)
	}
	return err
}

// testResult answers a connection test.
func testResult(c *gin.Context, cfg *BackendConfig, err error) {
	if err != nil {
		c.JSON(http.StatusOK, model.NewDataResponse(gin.H{
			"ok":      false,
			"message": connectError(cfg, err).Error(),
		}))
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(gin.H{
		"ok":      true,
		"message": "Connection successful",
	}))
}

// legacyConfig is the stored settings' legacy single backend, nil when
// there is none.
func legacyConfig(s AnalyticsBackendSettings) *BackendConfig {
	if s.ClickHouse == nil && s.Elasticsearch == nil {
		return nil
	}
	return &BackendConfig{Type: s.Type, ClickHouse: s.ClickHouse, Elasticsearch: s.Elasticsearch}
}

// SetRouteResolver sets the RouteIDResolver for Prometheus queries.
// Called after the route resolver is created in main.go.
func (h *AnalyticsBackendHandler) SetRouteResolver(resolver repository.RouteIDResolver) {
	h.routeResolver = resolver
}

// TestClickHouse tests a ClickHouse connection.
func (h *AnalyticsBackendHandler) TestClickHouse(c *gin.Context) {
	var req struct {
		Addr     string `json:"addr" binding:"required"`
		Database string `json:"database" binding:"required"`
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	cfg, err := h.withSaved(ctx, &BackendConfig{ClickHouse: &ClickHouseSettingsPayload{Addr: req.Addr,
		Database: req.Database, User: req.User, Password: req.Password}})
	if err == nil {
		ch := cfg.ClickHouse
		err = repository.TestClickHouseConnection(ctx, ch.Addr, ch.Database, ch.User, ch.Password)
	}
	testResult(c, cfg, err)
}

// TestElasticsearch tests an Elasticsearch connection.
func (h *AnalyticsBackendHandler) TestElasticsearch(c *gin.Context) {
	var req struct {
		Addresses []string `json:"addresses" binding:"required"`
		Username  string   `json:"username"`
		Password  string   `json:"password"`
		APIKey    string   `json:"api_key"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	cfg, err := h.withSaved(c.Request.Context(), &BackendConfig{Elasticsearch: &ESSettingsPayload{Addresses: req.Addresses,
		Username: req.Username, Password: req.Password, APIKey: req.APIKey}})
	if err == nil {
		es := cfg.Elasticsearch
		err = repository.TestElasticsearchConnection(es.Addresses, es.Username, es.Password, es.APIKey)
	}
	testResult(c, cfg, err)
}

// TestPrometheus tests a Prometheus/VictoriaMetrics connection.
func (h *AnalyticsBackendHandler) TestPrometheus(c *gin.Context) {
	var req struct {
		URL      string `json:"url" binding:"required"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	cfg, err := h.withSaved(ctx, &BackendConfig{Prometheus: &PrometheusSettingsPayload{URL: req.URL,
		Username: req.Username, Password: req.Password}})
	if err == nil {
		p := cfg.Prometheus
		err = repository.TestPrometheusConnection(ctx, p.URL, p.Username, p.Password)
	}
	testResult(c, cfg, err)
}

// SwitchBackend changes both trace and metrics backend at once (legacy).
func (h *AnalyticsBackendHandler) SwitchBackend(c *gin.Context) {
	var req AnalyticsBackendSettings
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}
	switch req.Type {
	case "postgresql", "clickhouse", "elasticsearch":
	default:
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "invalid type: must be postgresql, clickhouse, or elasticsearch"))
		return
	}

	h.switchSlots(c, &BackendConfig{Type: req.Type, ClickHouse: req.ClickHouse, Elasticsearch: req.Elasticsearch},
		true, true, func(ctx context.Context, cfg *BackendConfig) error {
			switch cfg.Type {
			case "clickhouse":
				if cfg.ClickHouse == nil {
					return fmt.Errorf("clickhouse config required")
				}
				return h.proxy.SwitchToClickHouse(ctx, cfg.ClickHouse.Addr, cfg.ClickHouse.Database,
					cfg.ClickHouse.User, cfg.ClickHouse.Password)
			case "elasticsearch":
				if cfg.Elasticsearch == nil {
					return fmt.Errorf("elasticsearch config required")
				}
				return h.proxy.SwitchToElasticsearch(ctx, cfg.Elasticsearch.Addresses, cfg.Elasticsearch.Username,
					cfg.Elasticsearch.Password, cfg.Elasticsearch.APIKey, indexPrefix(cfg.Elasticsearch))
			default:
				h.proxy.SwitchToPostgreSQL()
				return nil
			}
		}, "analytics_backend", gin.H{
			"trace_backend":   req.Type,
			"metrics_backend": req.Type,
			"message":         "Backend switched successfully",
		})
}

// SwitchTraceBackend changes only the trace storage backend.
func (h *AnalyticsBackendHandler) SwitchTraceBackend(c *gin.Context) {
	var req BackendConfig
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}
	h.switchSlots(c, &req, true, false, h.applyTraceBackend, "trace_backend", gin.H{
		"trace_backend": req.Type,
		"message":       "Trace backend switched successfully",
	})
}

// SwitchMetricsBackend changes only the metrics storage backend.
func (h *AnalyticsBackendHandler) SwitchMetricsBackend(c *gin.Context) {
	var req BackendConfig
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}
	h.switchSlots(c, &req, false, true, h.applyMetricsBackend, "metrics_backend", gin.H{
		"metrics_backend": req.Type,
		"message":         "Metrics backend switched successfully",
	})
}

// switchSlots switches the trace and/or metrics backend to req: its
// secrets resolved against the saved backends, the result stored (the
// slot not switched as it is stored), then applied. A store that fails
// changes nothing; an apply that fails puts the stored settings back.
// Success is answered, and audited, only when both are done.
func (h *AnalyticsBackendHandler) switchSlots(c *gin.Context, req *BackendConfig, trace, metrics bool,
	apply func(context.Context, *BackendConfig) error, audited string, answer gin.H) {
	ctx := c.Request.Context()
	h.mu.Lock()
	defer h.mu.Unlock()

	existing, raw, err := h.load(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("SETTINGS_UNREADABLE", err.Error()))
		return
	}
	storedTrace, storedMetrics := slots(existing)
	saved := []*BackendConfig{storedTrace, storedMetrics}
	if !trace {
		saved = []*BackendConfig{storedMetrics, storedTrace}
	}
	plain, sealed, err := h.prepare(req, saved...)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	next := AnalyticsBackendSettings{TraceBackend: storedTrace, MetricsBackend: storedMetrics}
	if trace {
		next.TraceBackend = sealed
	}
	if metrics {
		next.MetricsBackend = copyConfig(sealed)
	}
	for _, slot := range []**BackendConfig{&next.TraceBackend, &next.MetricsBackend} {
		if *slot == nil {
			*slot = &BackendConfig{Type: "postgresql"}
		}
		// what was stored in the clear (before sealing) is sealed now;
		// without the key it stays as it was
		if s, err := sealConfig(h.sealer, *slot); err == nil {
			*slot = s
		}
	}
	data, err := json.Marshal(next)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("PERSIST_FAILED", err.Error()))
		return
	}
	userID, _ := middleware.GetUserID(c)
	if err := h.settings.Upsert(ctx, "analytics_backend", data, userID); err != nil {
		h.logger.Error("failed to persist analytics backend setting", zap.Error(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("PERSIST_FAILED", err.Error()))
		return
	}

	if err := apply(ctx, plain); err != nil {
		var undo error
		if raw == nil {
			undo = h.settings.Delete(ctx, "analytics_backend")
		} else {
			undo = h.settings.Upsert(ctx, "analytics_backend", raw, userID)
		}
		if undo != nil {
			h.logger.Error("failed to restore the analytics backend setting", zap.Error(undo))
		}
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("SWITCH_FAILED", connectError(plain, err).Error()))
		return
	}

	h.auditor.LogSuccess(c, "update", audited, nil, "")
	h.logger.Info("analytics backend switched", zap.String("which", audited), zap.String("type", req.Type))
	c.JSON(http.StatusOK, model.NewDataResponse(answer))
}

// indexPrefix is the configured Elasticsearch index prefix, fuseone when
// none is.
func indexPrefix(es *ESSettingsPayload) string {
	if es.IndexPrefix == "" {
		return "fuseone"
	}
	return es.IndexPrefix
}

// GetStatus returns the current analytics backend status.
func (h *AnalyticsBackendHandler) GetStatus(c *gin.Context) {
	c.JSON(http.StatusOK, model.NewDataResponse(gin.H{
		"type":            string(h.proxy.CurrentTraceType()), // backward compat
		"trace_backend":   string(h.proxy.CurrentTraceType()),
		"metrics_backend": string(h.proxy.CurrentMetricsType()),
	}))
}

// InitFromSettings reads the analytics_backend setting and switches if needed.
func (h *AnalyticsBackendHandler) InitFromSettings(ctx context.Context) {
	raw, err := h.settings.Get(ctx, "analytics_backend")
	if err != nil || raw == nil {
		h.initLegacyClickHouse(ctx)
		return
	}

	var settings AnalyticsBackendSettings
	if json.Unmarshal(raw, &settings) != nil {
		return
	}

	// New split format
	if settings.TraceBackend != nil || settings.MetricsBackend != nil {
		if settings.TraceBackend != nil {
			cfg, err := openConfig(h.sealer, settings.TraceBackend)
			if err == nil {
				err = h.applyTraceBackend(ctx, cfg)
			}
			if err != nil {
				h.logger.Warn("failed to init trace backend", zap.String("type", settings.TraceBackend.Type), zap.Error(err))
			}
		}
		if settings.MetricsBackend != nil {
			cfg, err := openConfig(h.sealer, settings.MetricsBackend)
			if err == nil {
				err = h.applyMetricsBackend(ctx, cfg)
			}
			if err != nil {
				h.logger.Warn("failed to init metrics backend", zap.String("type", settings.MetricsBackend.Type), zap.Error(err))
			}
		}
		return
	}

	// Legacy single-backend format: apply to both
	switch settings.Type {
	case "clickhouse":
		if settings.ClickHouse != nil {
			if err := h.proxy.SwitchToClickHouse(ctx,
				settings.ClickHouse.Addr, settings.ClickHouse.Database,
				settings.ClickHouse.User, settings.ClickHouse.Password,
			); err != nil {
				h.logger.Warn("failed to init ClickHouse backend", zap.Error(err))
			}
		}
	case "elasticsearch":
		if settings.Elasticsearch != nil {
			prefix := settings.Elasticsearch.IndexPrefix
			if prefix == "" {
				prefix = "fuseone"
			}
			if err := h.proxy.SwitchToElasticsearch(ctx,
				settings.Elasticsearch.Addresses, settings.Elasticsearch.Username,
				settings.Elasticsearch.Password, settings.Elasticsearch.APIKey, prefix,
			); err != nil {
				h.logger.Warn("failed to init Elasticsearch backend", zap.Error(err))
			}
		}
	}
}

// ---------- Internal helpers ----------

func (h *AnalyticsBackendHandler) applyTraceBackend(ctx context.Context, cfg *BackendConfig) error {
	switch cfg.Type {
	case "postgresql":
		h.proxy.SwitchTraceToPostgreSQL()
		return nil
	case "clickhouse":
		if cfg.ClickHouse == nil {
			return fmt.Errorf("clickhouse config required")
		}
		return h.proxy.SwitchTraceToClickHouse(ctx,
			cfg.ClickHouse.Addr, cfg.ClickHouse.Database,
			cfg.ClickHouse.User, cfg.ClickHouse.Password)
	case "elasticsearch":
		if cfg.Elasticsearch == nil {
			return fmt.Errorf("elasticsearch config required")
		}
		prefix := cfg.Elasticsearch.IndexPrefix
		if prefix == "" {
			prefix = "fuseone"
		}
		return h.proxy.SwitchTraceToElasticsearch(ctx,
			cfg.Elasticsearch.Addresses, cfg.Elasticsearch.Username,
			cfg.Elasticsearch.Password, cfg.Elasticsearch.APIKey, prefix)
	default:
		return fmt.Errorf("invalid trace backend type: %s", cfg.Type)
	}
}

func (h *AnalyticsBackendHandler) applyMetricsBackend(ctx context.Context, cfg *BackendConfig) error {
	switch cfg.Type {
	case "postgresql":
		h.proxy.SwitchMetricsToPostgreSQL()
		return nil
	case "clickhouse":
		if cfg.ClickHouse == nil {
			return fmt.Errorf("clickhouse config required")
		}
		return h.proxy.SwitchMetricsToClickHouse(ctx,
			cfg.ClickHouse.Addr, cfg.ClickHouse.Database,
			cfg.ClickHouse.User, cfg.ClickHouse.Password)
	case "elasticsearch":
		if cfg.Elasticsearch == nil {
			return fmt.Errorf("elasticsearch config required")
		}
		prefix := cfg.Elasticsearch.IndexPrefix
		if prefix == "" {
			prefix = "fuseone"
		}
		return h.proxy.SwitchMetricsToElasticsearch(ctx,
			cfg.Elasticsearch.Addresses, cfg.Elasticsearch.Username,
			cfg.Elasticsearch.Password, cfg.Elasticsearch.APIKey, prefix)
	case "prometheus", "victoriametrics":
		if cfg.Prometheus == nil {
			return fmt.Errorf("prometheus config required")
		}
		backendType := repository.BackendPrometheus
		if cfg.Type == "victoriametrics" {
			backendType = repository.BackendVictoriaMetrics
		}
		return h.proxy.SwitchMetricsToPrometheus(ctx, backendType,
			cfg.Prometheus.URL, cfg.Prometheus.Username, cfg.Prometheus.Password,
			h.routeResolver)
	default:
		return fmt.Errorf("invalid metrics backend type: %s", cfg.Type)
	}
}

func (h *AnalyticsBackendHandler) initLegacyClickHouse(ctx context.Context) {
	chRaw, chErr := h.settings.Get(ctx, "clickhouse")
	if chErr != nil || chRaw == nil {
		return
	}
	var legacy struct {
		Enabled  bool   `json:"enabled"`
		Addr     string `json:"addr"`
		Database string `json:"database"`
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if json.Unmarshal(chRaw, &legacy) == nil && legacy.Enabled {
		if err := h.proxy.SwitchToClickHouse(ctx, legacy.Addr, legacy.Database, legacy.User, legacy.Password); err != nil {
			h.logger.Warn("failed to init ClickHouse from legacy setting", zap.Error(err))
		}
	}
}
