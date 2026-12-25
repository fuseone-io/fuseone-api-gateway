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
	// one switch (or reconciliation) at a time: each reads, stores and
	// applies the settings
	mu sync.Mutex
	// the stored trace and metrics backends in use, as stored (see
	// fingerprint): a reconciliation connects only those that changed
	applied struct{ trace, metrics string }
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
	if legacy == nil {
		return existing, nil, nil
	}
	if err := json.Unmarshal(legacy, &ch); err != nil {
		return existing, nil, fmt.Errorf("reading the legacy ClickHouse setting: %w", err)
	}
	if ch.Enabled {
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
// the saved backends: the same credentials a switch of slot (trace or
// metrics) would take. With no slot (older consoles), the trace backend
// is preferred.
func (h *AnalyticsBackendHandler) withSaved(ctx context.Context, cfg *BackendConfig, slot string) (*BackendConfig, error) {
	stored, _, err := h.load(ctx)
	if err != nil {
		return nil, err
	}
	trace, metrics := slots(stored)
	saved := []*BackendConfig{trace, metrics}
	if slot == "metrics" {
		saved = []*BackendConfig{metrics, trace}
	}
	return openConfig(h.sealer, resolve(cfg, saved...))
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
		// trace or metrics: the tab testing it
		Slot string `json:"slot"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	cfg, err := h.withSaved(ctx, &BackendConfig{ClickHouse: &ClickHouseSettingsPayload{Addr: req.Addr,
		Database: req.Database, User: req.User, Password: req.Password}}, req.Slot)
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
		// trace or metrics: the tab testing it
		Slot string `json:"slot"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	cfg, err := h.withSaved(ctx, &BackendConfig{Elasticsearch: &ESSettingsPayload{Addresses: req.Addresses,
		Username: req.Username, Password: req.Password, APIKey: req.APIKey}}, req.Slot)
	if err == nil {
		es := cfg.Elasticsearch
		err = repository.TestElasticsearchConnection(ctx, es.Addresses, es.Username, es.Password, es.APIKey)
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
		Username: req.Username, Password: req.Password}}, "metrics")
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
		true, true, "analytics_backend", gin.H{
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
	h.switchSlots(c, &req, true, false, "trace_backend", gin.H{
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
	h.switchSlots(c, &req, false, true, "metrics_backend", gin.H{
		"metrics_backend": req.Type,
		"message":         "Metrics backend switched successfully",
	})
}

// switchSlots switches the trace and/or metrics backend to req, in three
// steps: its secrets resolved against the saved backends, it is connected
// and checked; then the settings are stored (the slot not switched as it
// is stored), only over the ones read, so that a switch of another
// instance in between is not overwritten; then the connection checked is
// put in use. A step that fails leaves the settings and the backends in
// use as they were; success is answered, and audited, once all are done.
// The oldest ClickHouse setting, migrated, goes in the same write.
func (h *AnalyticsBackendHandler) switchSlots(c *gin.Context, req *BackendConfig, trace, metrics bool, audited string, answer gin.H) {
	ctx := c.Request.Context()
	// one switch at a time here; between instances, the conditional write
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
	candidate, err := h.connect(ctx, plain, trace, metrics)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("SWITCH_FAILED", connectError(plain, err).Error()))
		return
	}
	defer candidate.Discard() // nothing once published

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
	written, err := h.settings.Swap(ctx, "analytics_backend", raw, data, userID, "clickhouse")
	if err != nil {
		h.logger.Error("failed to persist analytics backend setting", zap.Error(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("PERSIST_FAILED", err.Error()))
		return
	}
	if !written {
		c.JSON(http.StatusConflict, model.NewErrorResponse("CONFLICT",
			"the analytics backends were changed meanwhile: reload them and try again"))
		return
	}

	h.proxy.Publish(candidate)
	// in use as stored; the slot not switched stays as it was in use (the
	// same backend, sealed now maybe)
	if trace {
		h.applied.trace = fingerprint(next.TraceBackend)
	} else if h.applied.trace == fingerprint(storedTrace) {
		h.applied.trace = fingerprint(next.TraceBackend)
	}
	if metrics {
		h.applied.metrics = fingerprint(next.MetricsBackend)
	} else if h.applied.metrics == fingerprint(storedMetrics) {
		h.applied.metrics = fingerprint(next.MetricsBackend)
	}
	h.auditor.LogSuccess(c, "update", audited, nil, "")
	h.logger.Info("analytics backend switched", zap.String("which", audited), zap.String("type", req.Type))
	c.JSON(http.StatusOK, model.NewDataResponse(answer))
}

// connect connects cfg (opened) as the trace and/or metrics backend,
// checked and not in use yet.
func (h *AnalyticsBackendHandler) connect(ctx context.Context, cfg *BackendConfig, trace, metrics bool) (*repository.Candidate, error) {
	t := repository.BackendTarget{Type: repository.AnalyticsBackendType(cfg.Type)}
	switch cfg.Type {
	case "postgresql":
	case "clickhouse":
		ch := cfg.ClickHouse
		if ch == nil {
			return nil, fmt.Errorf("clickhouse config required")
		}
		t.Addr, t.Database, t.User, t.Password = ch.Addr, ch.Database, ch.User, ch.Password
	case "elasticsearch":
		es := cfg.Elasticsearch
		if es == nil {
			return nil, fmt.Errorf("elasticsearch config required")
		}
		t.Addresses, t.User, t.Password, t.APIKey, t.IndexPrefix = es.Addresses, es.Username, es.Password, es.APIKey, es.IndexPrefix
	case "prometheus", "victoriametrics":
		p := cfg.Prometheus
		if p == nil {
			return nil, fmt.Errorf("prometheus config required")
		}
		t.URL, t.User, t.Password, t.Resolver = p.URL, p.Username, p.Password, h.routeResolver
	default:
		return nil, fmt.Errorf("invalid backend type: %s", cfg.Type)
	}
	switch {
	case trace && metrics:
		return h.proxy.ConnectBoth(ctx, t)
	case trace:
		return h.proxy.ConnectTrace(ctx, t)
	default:
		return h.proxy.ConnectMetrics(ctx, t)
	}
}

// GetStatus returns the current analytics backend status.
func (h *AnalyticsBackendHandler) GetStatus(c *gin.Context) {
	c.JSON(http.StatusOK, model.NewDataResponse(gin.H{
		"type":            string(h.proxy.CurrentTraceType()), // backward compat
		"trace_backend":   string(h.proxy.CurrentTraceType()),
		"metrics_backend": string(h.proxy.CurrentMetricsType()),
	}))
}

// InitFromSettings puts in use the stored backends (any format); one that
// cannot be connected leaves PostgreSQL in its place.
func (h *AnalyticsBackendHandler) InitFromSettings(ctx context.Context) {
	h.Reconcile(ctx)
}

// fingerprint is a stored backend as it is stored ("" for none): two
// equal are the same backend.
func fingerprint(cfg *BackendConfig) string {
	if cfg == nil {
		return ""
	}
	data, _ := json.Marshal(cfg)
	return string(data)
}

// Reconcile puts in use the stored backends that are not in use yet: those
// another instance switched to, or that could not be connected before. One
// that cannot be connected now leaves the one in use, and is tried again
// at the next reconciliation; none stored is PostgreSQL.
func (h *AnalyticsBackendHandler) Reconcile(ctx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()

	existing, _, err := h.load(ctx)
	if err != nil {
		h.logger.Warn("failed to read the analytics backends", zap.Error(err))
		return
	}
	trace, metrics := slots(existing)
	traceFP, metricsFP := fingerprint(trace), fingerprint(metrics)
	use := func(cfg *BackendConfig, forTrace, forMetrics bool, which string) bool {
		if cfg == nil {
			cfg = &BackendConfig{Type: "postgresql"}
		}
		opened, err := openConfig(h.sealer, cfg)
		var candidate *repository.Candidate
		if err == nil {
			candidate, err = h.connect(ctx, opened, forTrace, forMetrics)
		}
		if err != nil {
			h.logger.Warn("failed to connect the "+which+" backend stored, the one in use is kept",
				zap.String("type", cfg.Type), zap.Error(err))
			return false
		}
		h.proxy.Publish(candidate)
		return true
	}
	traceChanged, metricsChanged := traceFP != h.applied.trace, metricsFP != h.applied.metrics
	// one backend for both (the legacy single one): one connection
	if traceChanged && metricsChanged && traceFP == metricsFP && trace != nil {
		if use(trace, true, true, "analytics") {
			h.applied.trace, h.applied.metrics = traceFP, metricsFP
		}
		return
	}
	if traceChanged && use(trace, true, false, "trace") {
		h.applied.trace = traceFP
	}
	if metricsChanged && use(metrics, false, true, "metrics") {
		h.applied.metrics = metricsFP
	}
}
