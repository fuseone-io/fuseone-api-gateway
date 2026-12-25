// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
)

// AnalyticsBackendType identifies the active storage engine.
type AnalyticsBackendType string

const (
	BackendPostgreSQL      AnalyticsBackendType = "postgresql"
	BackendClickHouse      AnalyticsBackendType = "clickhouse"
	BackendElasticsearch   AnalyticsBackendType = "elasticsearch"
	BackendPrometheus      AnalyticsBackendType = "prometheus"
	BackendVictoriaMetrics AnalyticsBackendType = "victoriametrics"
)

// TraceBackendInfo holds the active trace querier.
type TraceBackendInfo struct {
	Type    AnalyticsBackendType
	Querier TraceQuerier
	closeFn func()
}

// MetricsBackendInfo holds the active metrics querier.
type MetricsBackendInfo struct {
	Type    AnalyticsBackendType
	Querier MetricsQuerier
	closeFn func()
}

// AnalyticsProxy implements both TraceQuerier and MetricsQuerier,
// delegating to independently switchable backends. Thread-safe via atomic.Value.
type AnalyticsProxy struct {
	traceBackend   atomic.Value // *TraceBackendInfo
	metricsBackend atomic.Value // *MetricsBackendInfo
	pgPool         *pgxpool.Pool
	mu             sync.Mutex
	logger         *zap.Logger
	// told each metrics switch, with whether the new backend is external
	onMetrics func(external bool)
}

// NewAnalyticsProxy creates a proxy defaulting to PostgreSQL for both trace and metrics.
func NewAnalyticsProxy(pgPool *pgxpool.Pool, logger *zap.Logger) *AnalyticsProxy {
	p := &AnalyticsProxy{
		pgPool: pgPool,
		logger: logger,
	}
	p.traceBackend.Store(&TraceBackendInfo{
		Type:    BackendPostgreSQL,
		Querier: NewTraceRepository(pgPool),
		closeFn: func() {},
	})
	p.metricsBackend.Store(&MetricsBackendInfo{
		Type:    BackendPostgreSQL,
		Querier: NewMetricsRepository(pgPool),
		closeFn: func() {},
	})
	return p
}

// traceInfo returns the current trace backend.
func (p *AnalyticsProxy) traceInfo() *TraceBackendInfo {
	return p.traceBackend.Load().(*TraceBackendInfo)
}

// metricsInfo returns the current metrics backend.
func (p *AnalyticsProxy) metricsInfo() *MetricsBackendInfo {
	return p.metricsBackend.Load().(*MetricsBackendInfo)
}

// CurrentTraceType returns the active trace backend type.
func (p *AnalyticsProxy) CurrentTraceType() AnalyticsBackendType {
	return p.traceInfo().Type
}

// CurrentMetricsType returns the active metrics backend type.
func (p *AnalyticsProxy) CurrentMetricsType() AnalyticsBackendType {
	return p.metricsInfo().Type
}

// CurrentType returns the trace backend type (backward compat).
func (p *AnalyticsProxy) CurrentType() AnalyticsBackendType {
	return p.CurrentTraceType()
}

// IsExternalMetrics returns true if the metrics backend is Prometheus or VictoriaMetrics.
// OnMetricsSwitch tells f of each switch of the metrics backend, with
// whether the new one is external (Prometheus, VictoriaMetrics): before the
// switch to an external one (a stop writes its last batch to the backend
// it collected for), after it otherwise. f runs while the switch holds the
// proxy: it may write metrics through it, not switch it.
func (p *AnalyticsProxy) OnMetricsSwitch(f func(external bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onMetrics = f
}

func (p *AnalyticsProxy) IsExternalMetrics() bool {
	t := p.CurrentMetricsType()
	return t == BackendPrometheus || t == BackendVictoriaMetrics
}

// ---------- Candidates: connected, then published ----------

// BackendTarget is a backend to connect to: the fields of its Type.
type BackendTarget struct {
	Type AnalyticsBackendType
	// ClickHouse
	Addr, Database string
	// Elasticsearch
	Addresses           []string
	APIKey, IndexPrefix string
	// Prometheus, VictoriaMetrics
	URL      string
	Resolver RouteIDResolver
	// ClickHouse, Elasticsearch, Prometheus
	User, Password string
}

// Candidate is a backend connected and checked, not in use yet: Publish
// puts it in use, Discard lets it go.
type Candidate struct {
	trace   *TraceBackendInfo
	metrics *MetricsBackendInfo
	discard func()
	target  BackendTarget
}

// Discard closes what c connected (nothing once it is published).
func (c *Candidate) Discard() {
	if c != nil && c.discard != nil {
		c.discard()
		c.discard = nil
	}
}

// ConnectTrace connects t as a trace backend.
func (p *AnalyticsProxy) ConnectTrace(ctx context.Context, t BackendTarget) (*Candidate, error) {
	return p.connect(ctx, t, true, false)
}

// ConnectMetrics connects t as a metrics backend.
func (p *AnalyticsProxy) ConnectMetrics(ctx context.Context, t BackendTarget) (*Candidate, error) {
	return p.connect(ctx, t, false, true)
}

// ConnectBoth connects t as the trace and the metrics backend.
func (p *AnalyticsProxy) ConnectBoth(ctx context.Context, t BackendTarget) (*Candidate, error) {
	return p.connect(ctx, t, true, true)
}

func (p *AnalyticsProxy) connect(ctx context.Context, t BackendTarget, trace, metrics bool) (*Candidate, error) {
	c := &Candidate{target: t, discard: func() {}}
	switch t.Type {
	case BackendPostgreSQL:
		if trace {
			c.trace = &TraceBackendInfo{Type: t.Type, Querier: NewTraceRepository(p.pgPool), closeFn: func() {}}
		}
		if metrics {
			c.metrics = &MetricsBackendInfo{Type: t.Type, Querier: NewMetricsRepository(p.pgPool), closeFn: func() {}}
		}

	case BackendClickHouse:
		conn, err := NewClickHouseConn(t.Addr, t.Database, t.User, t.Password)
		if err != nil {
			return nil, fmt.Errorf("clickhouse connect: %w", err)
		}
		if err := conn.Ping(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("clickhouse ping: %w", err)
		}
		if err := EnsureClickHouseSchema(ctx, conn); err != nil {
			conn.Close()
			return nil, fmt.Errorf("clickhouse schema: %w", err)
		}
		// the connection is closed once every backend using it is replaced
		var users atomic.Int32
		release := func() {
			if users.Add(-1) == 0 {
				conn.Close()
			}
		}
		if trace {
			users.Add(1)
			c.trace = &TraceBackendInfo{Type: t.Type, Querier: NewClickHouseTraceRepository(conn), closeFn: release}
		}
		if metrics {
			users.Add(1)
			c.metrics = &MetricsBackendInfo{Type: t.Type, Querier: NewClickHouseMetricsRepository(conn), closeFn: release}
		}
		c.discard = func() { conn.Close() }

	case BackendElasticsearch:
		client, err := NewElasticsearchClient(t.Addresses, t.User, t.Password, t.APIKey)
		if err != nil {
			return nil, fmt.Errorf("elasticsearch connect: %w", err)
		}
		// A stalled candidate must not hold a reconciliation or switch indefinitely.
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := PingElasticsearch(ctx, client); err != nil {
			return nil, fmt.Errorf("elasticsearch ping: %w", err)
		}
		prefix := t.IndexPrefix
		if prefix == "" {
			prefix = "fuseone"
		}
		if err := EnsureElasticsearchSchema(ctx, client, prefix); err != nil {
			return nil, fmt.Errorf("elasticsearch schema: %w", err)
		}
		if trace {
			c.trace = &TraceBackendInfo{Type: t.Type, Querier: NewESTraceRepository(client, prefix), closeFn: func() {}}
		}
		if metrics {
			c.metrics = &MetricsBackendInfo{Type: t.Type, Querier: NewESMetricsRepository(client, prefix), closeFn: func() {}}
		}

	case BackendPrometheus, BackendVictoriaMetrics:
		if trace {
			return nil, fmt.Errorf("invalid trace backend type: %s", t.Type)
		}
		client := NewPrometheusClient(t.URL, t.User, t.Password)
		if err := client.TestConnection(ctx); err != nil {
			return nil, fmt.Errorf("prometheus connect: %w", err)
		}
		c.metrics = &MetricsBackendInfo{Type: t.Type, Querier: NewPrometheusMetricsRepository(client, t.Resolver), closeFn: func() {}}

	default:
		return nil, fmt.Errorf("invalid backend type: %s", t.Type)
	}
	return c, nil
}

// Publish puts c in use, in place of the backends it replaces.
func (p *AnalyticsProxy) Publish(c *Candidate) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c.trace != nil {
		p.switchTraceLocked(c.trace.Type, c.trace.Querier, c.trace.closeFn)
	}
	if c.metrics != nil {
		p.switchMetricsLocked(c.metrics.Type, c.metrics.Querier, c.metrics.closeFn)
	}
	c.discard = nil
	p.logger.Info("analytics backend switched", zap.String("type", string(c.target.Type)),
		zap.Bool("trace", c.trace != nil), zap.Bool("metrics", c.metrics != nil))
}

// connectAndPublish connects t and puts it in use.
func (p *AnalyticsProxy) connectAndPublish(ctx context.Context, t BackendTarget, trace, metrics bool) error {
	c, err := p.connect(ctx, t, trace, metrics)
	if err != nil {
		return err
	}
	p.Publish(c)
	return nil
}

// ---------- Switch at once (connect and publish) ----------

// SwitchToPostgreSQL reverts both backends to the built-in PostgreSQL.
func (p *AnalyticsProxy) SwitchToPostgreSQL() {
	_ = p.connectAndPublish(context.Background(), BackendTarget{Type: BackendPostgreSQL}, true, true)
}

// SwitchToClickHouse connects to ClickHouse and swaps both backends.
func (p *AnalyticsProxy) SwitchToClickHouse(ctx context.Context, addr, database, user, password string) error {
	return p.connectAndPublish(ctx, BackendTarget{Type: BackendClickHouse, Addr: addr, Database: database, User: user, Password: password}, true, true)
}

// SwitchMetricsToPostgreSQL switches only the metrics backend to PostgreSQL.
func (p *AnalyticsProxy) SwitchMetricsToPostgreSQL() {
	_ = p.connectAndPublish(context.Background(), BackendTarget{Type: BackendPostgreSQL}, false, true)
}

// SwitchMetricsToPrometheus switches metrics to an external Prometheus/VictoriaMetrics.
func (p *AnalyticsProxy) SwitchMetricsToPrometheus(ctx context.Context, backendType AnalyticsBackendType, baseURL, username, password string, resolver RouteIDResolver) error {
	return p.connectAndPublish(ctx, BackendTarget{Type: backendType, URL: baseURL, User: username, Password: password, Resolver: resolver}, false, true)
}

// ---------- Internal swap helpers ----------

func (p *AnalyticsProxy) switchTraceLocked(t AnalyticsBackendType, q TraceQuerier, closeFn func()) {
	old := p.traceInfo()
	p.traceBackend.Store(&TraceBackendInfo{Type: t, Querier: q, closeFn: closeFn})
	if old.Type != BackendPostgreSQL && old.closeFn != nil {
		go func() {
			time.Sleep(30 * time.Second)
			old.closeFn()
		}()
	}
}

func (p *AnalyticsProxy) switchMetricsLocked(t AnalyticsBackendType, q MetricsQuerier, closeFn func()) {
	old := p.metricsInfo()
	external := t == BackendPrometheus || t == BackendVictoriaMetrics
	// to an external backend: the collection stops first, its last batch
	// written to the backend it collected for; else it starts on the new one
	if p.onMetrics != nil && external {
		p.onMetrics(true)
	}
	p.metricsBackend.Store(&MetricsBackendInfo{Type: t, Querier: q, closeFn: closeFn})
	if p.onMetrics != nil && !external {
		p.onMetrics(false)
	}
	if old.Type != BackendPostgreSQL && old.closeFn != nil {
		go func() {
			time.Sleep(30 * time.Second)
			old.closeFn()
		}()
	}
}

// --- TraceQuerier delegation ---

func (p *AnalyticsProxy) InsertBatch(ctx context.Context, traces []model.RequestTrace) error {
	return p.traceInfo().Querier.InsertBatch(ctx, traces)
}

func (p *AnalyticsProxy) List(ctx context.Context, params model.TraceListParams) ([]model.RequestTrace, int, error) {
	return p.traceInfo().Querier.List(ctx, params)
}

func (p *AnalyticsProxy) GetByTraceID(ctx context.Context, traceID string) (*model.RequestTrace, error) {
	return p.traceInfo().Querier.GetByTraceID(ctx, traceID)
}

func (p *AnalyticsProxy) DeleteOlderThan(ctx context.Context, before time.Time) (int64, error) {
	return p.traceInfo().Querier.DeleteOlderThan(ctx, before)
}

func (p *AnalyticsProxy) EnsurePartition(ctx context.Context, month time.Time) error {
	return p.traceInfo().Querier.EnsurePartition(ctx, month)
}

// --- MetricsQuerier delegation ---

func (p *AnalyticsProxy) BatchUpsertMinute(ctx context.Context, rows []model.MetricsRow) error {
	return p.metricsInfo().Querier.BatchUpsertMinute(ctx, rows)
}

func (p *AnalyticsProxy) TimeSeries(ctx context.Context, filter MetricsFilter) ([]model.TimeSeriesPoint, error) {
	return p.metricsInfo().Querier.TimeSeries(ctx, filter)
}

func (p *AnalyticsProxy) Summary(ctx context.Context, filter MetricsFilter) (*model.MetricsSummary, error) {
	return p.metricsInfo().Querier.Summary(ctx, filter)
}

func (p *AnalyticsProxy) TopRoutes(ctx context.Context, filter MetricsFilter, limit int) ([]model.TopRoute, error) {
	return p.metricsInfo().Querier.TopRoutes(ctx, filter, limit)
}

func (p *AnalyticsProxy) TopConsumers(ctx context.Context, filter MetricsFilter, limit int) ([]model.TopConsumer, error) {
	return p.metricsInfo().Querier.TopConsumers(ctx, filter, limit)
}

func (p *AnalyticsProxy) RollupToHour(ctx context.Context) (int64, error) {
	return p.metricsInfo().Querier.RollupToHour(ctx)
}

func (p *AnalyticsProxy) RollupToDay(ctx context.Context) (int64, error) {
	return p.metricsInfo().Querier.RollupToDay(ctx)
}

func (p *AnalyticsProxy) CleanupExpired(ctx context.Context, ttl1mDays, ttl1hDays int) (int64, error) {
	return p.metricsInfo().Querier.CleanupExpired(ctx, ttl1mDays, ttl1hDays)
}
