// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// routeAccumulator holds running counters for a single route+consumer within one minute window.
type routeAccumulator struct {
	env            uuid.UUID // the environment of the source, or uuid.Nil
	routeName      string
	consumerName   string
	byID           bool            // routeName holds the route ID (fuseone-gw)
	statusCounts   map[int]int     // status_code -> delta count
	latencyBuckets map[float64]int // le_boundary -> delta cumulative count
	latencySum     float64
	latencyCount   int
	bandwidthIn    int64
	bandwidthOut   int64
}

// RouteNameResolver resolves APISIX route names to their object IDs.
// APISIX Prometheus metrics use the route *name* as the "route" label,
// but api_definitions stores the route *object ID* in apisix_route_ids.
// This resolver maintains a cached name→id mapping updated from the Admin API.
type RouteNameResolver struct {
	apisix *APISIXClient
	logger *zap.Logger
	// envs and clients, when set: the routes of every environment, each
	// listed through its own client (byEnv keeps each one's last map)
	envs    SystemPolicyEnvironments
	clients SystemPolicyClients
	byEnv   map[uuid.UUID]map[string]string

	mu      sync.RWMutex
	nameMap map[string]string // route name → route ID (names one environment has)
	idMap   map[string]string // route ID → route name
	// Route IDs and sources per environment, when set.
	envIDs  map[uuid.UUID]map[string]string
	sources map[string]uuid.UUID // metrics URL → the one environment listing it
}

// SetEnvironments makes the resolver know the routes of every environment,
// each listed through the client for the environment as it is now. Call
// before the first Refresh.
func (r *RouteNameResolver) SetEnvironments(envs SystemPolicyEnvironments, clients SystemPolicyClients) {
	r.envs, r.clients = envs, clients
	r.byEnv = make(map[uuid.UUID]map[string]string)
}

func NewRouteNameResolver(apisix *APISIXClient, logger *zap.Logger) *RouteNameResolver {
	return &RouteNameResolver{
		apisix:  apisix,
		logger:  logger,
		nameMap: make(map[string]string),
		idMap:   make(map[string]string),
	}
}

// Run refreshes the map at once and then every interval until ctx ends:
// for the users of the resolver with no scraper refreshing it (the
// Prometheus backend).
func (r *RouteNameResolver) Run(ctx context.Context, every time.Duration) {
	r.Refresh(ctx)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Refresh(ctx)
		}
	}
}

// Refresh fetches the routes (every environment's, when set) and rebuilds
// the name→id mapping. An environment that cannot be listed keeps the
// routes it last had.
func (r *RouteNameResolver) Refresh(ctx context.Context) {
	if r.envs != nil && r.clients != nil {
		r.refreshEnvironments(ctx)
		return
	}
	if r.apisix == nil {
		return
	}
	newMap, err := routeNames(ctx, r.apisix)
	if err != nil {
		r.logger.Warn("failed to refresh route name map", zap.Error(err))
		return
	}
	r.setRoutes(newMap)
	r.logger.Debug("route name map refreshed", zap.Int("routes", len(newMap)))
}

func (r *RouteNameResolver) refreshEnvironments(ctx context.Context) {
	envs, err := r.envs.List(ctx)
	if err != nil {
		r.logger.Warn("failed to list environments for the route name map", zap.Error(err))
		return
	}
	r.mu.RLock()
	previous := r.byEnv
	r.mu.RUnlock()
	byEnv := make(map[uuid.UUID]map[string]string, len(envs))
	sources := make(map[string]uuid.UUID)
	for _, env := range envs {
		for _, u := range strings.Split(env.MetricsURL, ",") {
			u = strings.TrimSpace(u)
			if u == "" {
				continue
			}
			if owner, exists := sources[u]; exists && owner != env.ID {
				// Once ambiguous, further entries cannot restore an owner.
				sources[u] = uuid.Nil
			} else {
				sources[u] = env.ID
			}
		}
	}
	for _, env := range envs {
		names := previous[env.ID]
		client, err := r.clients.ClientFor(ctx, env)
		if err == nil && client == nil {
			err = errNoAdminClient
		}
		if err == nil {
			var listed map[string]string
			if listed, err = routeNames(ctx, client); err == nil {
				names = listed
			}
		}
		if err != nil {
			r.logger.Warn("failed to refresh an environment's route names",
				zap.String("environment", env.Slug), zap.String("reason", adminBackupError(err)))
		}
		byEnv[env.ID] = names
	}
	// Keep both directions per environment. With no source, a name
	// must be unique and an ID must have a single unambiguous name.
	all, ids := make(map[string]string), make(map[string]string)
	reverse := make(map[uuid.UUID]map[string]string, len(byEnv))
	for env, names := range byEnv {
		local := make(map[string]string, len(names))
		for name, id := range names {
			if _, seen := all[name]; seen {
				all[name] = ""
			} else {
				all[name] = id
			}
			if old, seen := ids[id]; seen && old != name {
				ids[id] = ""
			} else {
				ids[id] = name
			}
			local[id] = name
		}
		reverse[env] = local
	}
	r.mu.Lock()
	r.nameMap, r.idMap = all, ids
	r.envIDs, r.sources = reverse, sources
	r.byEnv = byEnv
	r.mu.Unlock()
	r.logger.Debug("route name map refreshed", zap.Int("routes", len(ids)), zap.Int("environments", len(envs)))
}

// routeNames lists client's routes: name → id.
func routeNames(ctx context.Context, client *APISIXClient) (map[string]string, error) {
	list, err := client.List(ctx, "routes")
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(list.List))
	for _, node := range list.List {
		var val struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(node.Value, &val); err != nil {
			continue
		}
		if val.Name != "" && val.ID != "" {
			names[val.Name] = val.ID
		}
	}
	return names, nil
}

// setRoutes publishes the name → ID map and its reverse together.
func (r *RouteNameResolver) setRoutes(nameToID map[string]string) {
	ids := make(map[string]string, len(nameToID))
	for name, id := range nameToID {
		ids[id] = name
	}
	r.mu.Lock()
	r.nameMap, r.idMap = nameToID, ids
	r.mu.Unlock()
}

// Resolve returns the APISIX route object ID for a given route name.
// If no mapping exists, returns the name itself as fallback.
func (r *RouteNameResolver) Resolve(name string) string {
	return r.ResolveIn(uuid.Nil, name)
}

// ResolveIn keeps a known source local even if listing its routes failed
// or the metric still refers to a deleted route.
func (r *RouteNameResolver) ResolveIn(env uuid.UUID, name string) string {
	if r == nil {
		return name
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := r.nameMap
	if env != uuid.Nil {
		names = r.byEnv[env]
	}
	if id := names[name]; id != "" {
		return id
	}
	return name
}

// SourceEnvironment returns the environment whose metrics URL lists url,
// or uuid.Nil when none or more than one does.
func (r *RouteNameResolver) SourceEnvironment(url string) uuid.UUID {
	if r == nil {
		return uuid.Nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sources[url]
}

// GatewayEngine is the engine of the gateway the routes are of: the
// default environment's (when the client follows it).
func (r *RouteNameResolver) GatewayEngine(ctx context.Context) string {
	if r.envs != nil {
		envs, err := r.envs.List(ctx)
		if err == nil {
			for _, env := range envs {
				if env.IsDefault {
					if env.Engine == EngineFuseoneGW {
						return EngineFuseoneGW
					}
					return EngineAPISIX
				}
			}
		}
	}
	if r.apisix != nil && r.apisix.admin(ctx) != nil {
		return EngineFuseoneGW
	}
	return EngineAPISIX
}

// ReverseLookup returns a name only if the ID is unambiguous.
func (r *RouteNameResolver) ReverseLookup(id string) string {
	return r.ReverseLookupIn(uuid.Nil, id)
}

// ReverseLookupIn resolves a gateway label in the source environment.
func (r *RouteNameResolver) ReverseLookupIn(env uuid.UUID, id string) string {
	if r == nil {
		return id
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := r.idMap
	if env != uuid.Nil {
		ids = r.envIDs[env]
	}
	if name := ids[id]; name != "" {
		return name
	}
	return id
}

// MetricsScraper periodically scrapes APISIX Prometheus metrics and flushes to DB.
type MetricsScraper struct {
	cfg           *config.MetricsConfig
	repo          repository.MetricsQuerier
	logger        *zap.Logger
	httpClient    *http.Client
	routeResolver *RouteNameResolver

	mu           sync.Mutex
	currentMin   time.Time
	accumulators map[string]*routeAccumulator
	counters     counters
	env          uuid.UUID // the environment of the source being read
}

func NewMetricsScraper(cfg *config.MetricsConfig, repo repository.MetricsQuerier, apisix *APISIXClient, logger *zap.Logger) *MetricsScraper {
	return &MetricsScraper{
		cfg:           cfg,
		repo:          repo,
		logger:        logger,
		httpClient:    &http.Client{Timeout: 10 * time.Second},
		routeResolver: NewRouteNameResolver(apisix, logger),
		accumulators:  make(map[string]*routeAccumulator),
		currentMin:    time.Now().Truncate(time.Minute),
	}
}

// UseResolver makes the scraper resolve route names through r (shared with
// the analytics backend and the AI scraper), not the one it made.
func (s *MetricsScraper) UseResolver(r *RouteNameResolver) {
	if r != nil {
		s.routeResolver = r
	}
}

// Start launches the scraper loop. Blocks until ctx is cancelled.
func (s *MetricsScraper) Start(ctx context.Context) {
	scrapeInterval := time.Duration(s.cfg.ScrapeIntervalSec) * time.Second
	flushInterval := time.Duration(s.cfg.FlushIntervalSec) * time.Second

	scrapeTicker := time.NewTicker(scrapeInterval)
	flushTicker := time.NewTicker(flushInterval)
	defer scrapeTicker.Stop()
	defer flushTicker.Stop()

	// Initial route name→ID map refresh
	s.routeResolver.Refresh(ctx)

	s.logger.Info("metrics scraper started",
		zap.String("url", s.cfg.ScrapeURL),
		zap.Duration("scrape_interval", scrapeInterval),
		zap.Duration("flush_interval", flushInterval))

	for {
		select {
		case <-ctx.Done():
			s.flush(context.Background())
			s.logger.Info("metrics scraper stopped")
			return
		case <-scrapeTicker.C:
			if err := s.scrapeOnce(ctx); err != nil {
				s.logger.Warn("metrics scrape failed", zap.Error(err))
			}
		case <-flushTicker.C:
			// Refresh route name→ID mapping before flushing so new routes are resolved
			s.routeResolver.Refresh(ctx)
			s.flush(ctx)
		}
	}
}

func scrapeOne(ctx context.Context, client *http.Client, url string) (map[string]*dto.MetricFamily, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch metrics: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}
	families, err := parseFamilies(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("parse metrics: %w", err)
	}
	return families, nil
}

func (s *MetricsScraper) scrapeOnce(ctx context.Context) error {
	sources := scrapeSources(ctx, s.httpClient, s.cfg.ScrapeURL)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.processSources(sources)
	return sourceErrors(sources)
}

// parseFamilies parses Prometheus exposition text into metric families.
func parseFamilies(r io.Reader) (map[string]*dto.MetricFamily, error) {
	var parser expfmt.TextParser
	families, err := parser.TextToMetricFamilies(r)
	if err != nil {
		return nil, err
	}
	return families, nil
}

// processMetrics reads one source's families: a scraper with one endpoint.
func (s *MetricsScraper) processMetrics(families map[string]*dto.MetricFamily) {
	s.processSources([]scraped{{families: families}})
}

// processSources accumulates what each source's counters grew by.
func (s *MetricsScraper) processSources(sources []scraped) {
	s.counters.begin()
	for _, src := range sources {
		if src.err != nil {
			s.counters.keep(src.url)
			continue
		}
		s.counters.source(src.url)
		s.env = s.routeResolver.SourceEnvironment(src.url)
		s.processFamilies(src.families)
	}
	s.env = uuid.Nil
	s.counters.end(sources)
}

// processFamilies extracts route-level data from metric families and accumulates deltas.
func (s *MetricsScraper) processFamilies(families map[string]*dto.MetricFamily) {

	// Process apisix_http_status (counter)
	if fam, ok := families["apisix_http_status"]; ok {
		for _, m := range fam.Metric {
			route := getLabelValue(m.Label, "route")
			code := getLabelValue(m.Label, "code")
			node := getLabelValue(m.Label, "node")
			consumer := getLabelValue(m.Label, "consumer")
			if route == "" || m.Counter == nil {
				continue
			}

			key := fmt.Sprintf("http_status|%s|%s|%s|%s", route, code, node, consumer)
			delta := s.counters.delta(key, m.Counter.GetValue())
			if delta <= 0 {
				continue
			}

			acc := s.getOrCreateAccumulator(route, consumer)
			codeInt, _ := strconv.Atoi(code)
			acc.statusCounts[codeInt] += int(delta)
		}
	}

	// Process apisix_bandwidth (counter)
	if fam, ok := families["apisix_bandwidth"]; ok {
		for _, m := range fam.Metric {
			route := getLabelValue(m.Label, "route")
			bwType := getLabelValue(m.Label, "type")
			node := getLabelValue(m.Label, "node")
			consumer := getLabelValue(m.Label, "consumer")
			if route == "" || m.Counter == nil {
				continue
			}

			key := fmt.Sprintf("bandwidth|%s|%s|%s|%s", route, bwType, node, consumer)
			delta := s.counters.delta(key, m.Counter.GetValue())
			if delta <= 0 {
				continue
			}

			acc := s.getOrCreateAccumulator(route, consumer)
			switch bwType {
			case "ingress":
				acc.bandwidthIn += int64(delta)
			case "egress":
				acc.bandwidthOut += int64(delta)
			}
		}
	}

	// Process apisix_http_latency (histogram)
	if fam, ok := families["apisix_http_latency"]; ok {
		for _, m := range fam.Metric {
			route := getLabelValue(m.Label, "route")
			latType := getLabelValue(m.Label, "type")
			if route == "" || latType != "apisix" || m.Histogram == nil {
				continue
			}

			node := getLabelValue(m.Label, "node")
			consumer := getLabelValue(m.Label, "consumer")

			key := fmt.Sprintf("latency|%s|%s|%s", route, node, consumer)
			s.histogramDelta(key, m.Histogram, 1, func() *routeAccumulator {
				return s.getOrCreateAccumulator(route, consumer)
			})
		}
	}

	s.processGwMetrics(families)
}

// processGwMetrics reads fuseone-gw's families: its APISIX-like ones when
// the data plane exposes them (by route ID, with the consumer and
// bandwidth), else, from a data plane before them, requests by route ID and
// status and the request duration histogram, without consumer or
// bandwidth. Histograms are in seconds, turned into milliseconds (the unit
// of APISIX's).
func (s *MetricsScraper) processGwMetrics(families map[string]*dto.MetricFamily) {
	if _, ok := families["fuseone_gw_http_status_total"]; ok {
		s.processGwHTTPFamilies(families)
		return
	}
	if fam, ok := families["fuseone_gw_requests_total"]; ok {
		for _, m := range fam.Metric {
			route := getLabelValue(m.Label, "route")
			status := getLabelValue(m.Label, "status")
			if route == "" || m.Counter == nil {
				continue
			}
			key := fmt.Sprintf("gw_requests|%s|%s", route, status)
			if delta := s.counters.delta(key, m.Counter.GetValue()); delta > 0 {
				code, _ := strconv.Atoi(status)
				s.getOrCreateGwAccumulator(route, "").statusCounts[code] += int(delta)
			}
		}
	}

	if fam, ok := families["fuseone_gw_request_duration_seconds"]; ok {
		for _, m := range fam.Metric {
			route := getLabelValue(m.Label, "route")
			if route == "" || m.Histogram == nil {
				continue
			}
			// seconds, made milliseconds as APISIX reports them
			s.histogramDelta("gw_latency|"+route, m.Histogram, 1000, func() *routeAccumulator {
				return s.getOrCreateGwAccumulator(route, "")
			})
		}
	}
}

// processGwHTTPFamilies reads fuseone_gw_http_status_total,
// fuseone_gw_bandwidth_bytes_total and fuseone_gw_http_latency_seconds
// (type request: the whole request, as the older family).
func (s *MetricsScraper) processGwHTTPFamilies(families map[string]*dto.MetricFamily) {
	series := func(m *dto.Metric, first string) (route, consumer, key string) {
		route = getLabelValue(m.Label, "route")
		consumer = getLabelValue(m.Label, "consumer")
		key = strings.Join([]string{first, route, getLabelValue(m.Label, "service"),
			consumer, getLabelValue(m.Label, "node")}, "|")
		return
	}
	for _, m := range families["fuseone_gw_http_status_total"].GetMetric() {
		code := getLabelValue(m.Label, "code")
		route, consumer, key := series(m, "gw_status|"+code)
		if route == "" || m.Counter == nil {
			continue
		}
		if delta := s.counters.delta(key, m.Counter.GetValue()); delta > 0 {
			c, _ := strconv.Atoi(code)
			s.getOrCreateGwAccumulator(route, consumer).statusCounts[c] += int(delta)
		}
	}
	for _, m := range families["fuseone_gw_bandwidth_bytes_total"].GetMetric() {
		kind := getLabelValue(m.Label, "type")
		route, consumer, key := series(m, "gw_bandwidth|"+kind)
		if route == "" || m.Counter == nil {
			continue
		}
		delta := s.counters.delta(key, m.Counter.GetValue())
		if delta <= 0 {
			continue
		}
		acc := s.getOrCreateGwAccumulator(route, consumer)
		switch kind {
		case "ingress":
			acc.bandwidthIn += int64(delta)
		case "egress":
			acc.bandwidthOut += int64(delta)
		}
	}
	for _, m := range families["fuseone_gw_http_latency_seconds"].GetMetric() {
		if getLabelValue(m.Label, "type") != "request" || m.Histogram == nil {
			continue
		}
		route, consumer, key := series(m, "gw_http_latency")
		if route == "" {
			continue
		}
		s.histogramDelta(key, m.Histogram, 1000, func() *routeAccumulator {
			return s.getOrCreateGwAccumulator(route, consumer)
		})
	}
}

// histogramDelta adds what a histogram grew by since the last scrape to the
// accumulator acc gives, its bounds scaled by unit. The histogram is one
// counter: when its count went down (the exporter restarted), its buckets,
// sum and count are all taken from the new process. Every bucket is kept,
// those that did not grow too, so that they still bound the ones above.
func (s *MetricsScraper) histogramDelta(key string, h *dto.Histogram, unit float64,
	acc func() *routeAccumulator) {
	c := &s.counters
	count := float64(h.GetSampleCount())
	sum := h.GetSampleSum() * unit
	countKey, sumKey := key+"|count", key+"|sum"
	c.record(countKey, count)
	c.record(sumKey, sum)
	bucketKey := func(le float64) string { return fmt.Sprintf("%s|le|%v", key, le) }
	for _, b := range h.Bucket {
		c.record(bucketKey(b.GetUpperBound()*unit), float64(b.GetCumulativeCount()))
	}
	if c.skip {
		return
	}
	prevCount, seen := c.last(countKey)
	reset := !seen || count < prevCount
	delta := func(k string, v float64) float64 {
		if reset {
			return v
		}
		prev, _ := c.last(k)
		return math.Max(0, v-prev)
	}
	countDelta := delta(countKey, count)
	if countDelta == 0 {
		return
	}
	a := acc()
	if a.latencyBuckets == nil {
		a.latencyBuckets = make(map[float64]int)
	}
	for _, b := range h.Bucket {
		le := b.GetUpperBound() * unit
		a.latencyBuckets[le] += int(delta(bucketKey(le), float64(b.GetCumulativeCount())))
	}
	if _, ok := a.latencyBuckets[math.Inf(1)]; !ok {
		a.latencyBuckets[math.Inf(1)] += int(countDelta)
	}
	a.latencySum += delta(sumKey, sum)
	a.latencyCount += int(countDelta)
}

// getOrCreateGwAccumulator keys fuseone-gw's routes by ID: its labels carry
// the route object ID, not the name.
func (s *MetricsScraper) getOrCreateGwAccumulator(routeID, consumer string) *routeAccumulator {
	acc := s.getOrCreateAccumulator(routeID, consumer)
	acc.byID = true
	return acc
}

// accumulatorKey builds the map key for route+consumer combination, in
// the environment of the source when it has one.
func accumulatorKey(env uuid.UUID, route, consumer string) string {
	if env == uuid.Nil {
		return route + "|" + consumer
	}
	return env.String() + "|" + route + "|" + consumer
}

func (s *MetricsScraper) getOrCreateAccumulator(route, consumer string) *routeAccumulator {
	key := accumulatorKey(s.env, route, consumer)
	acc, ok := s.accumulators[key]
	if !ok {
		acc = &routeAccumulator{
			env:            s.env,
			routeName:      route,
			consumerName:   consumer,
			statusCounts:   make(map[int]int),
			latencyBuckets: make(map[float64]int),
		}
		s.accumulators[key] = acc
	}
	return acc
}

func (s *MetricsScraper) flush(ctx context.Context) {
	s.mu.Lock()
	rows := s.buildRows()
	s.accumulators = make(map[string]*routeAccumulator)
	s.mu.Unlock()

	if len(rows) == 0 {
		return
	}

	if err := s.repo.BatchUpsertMinute(ctx, rows); err != nil {
		s.logger.Warn("metrics flush failed", zap.Error(err), zap.Int("rows", len(rows)))
		return
	}

	s.logger.Debug("metrics flushed", zap.Int("rows", len(rows)))
}

// buildRows converts accumulators into MetricsRow slice for DB insertion.
func (s *MetricsScraper) buildRows() []model.MetricsRow {
	now := time.Now().Truncate(time.Minute)
	rows := make([]model.MetricsRow, 0, len(s.accumulators))

	for _, acc := range s.accumulators {
		var s2xx, s3xx, s4xx, s5xx, total int
		for code, count := range acc.statusCounts {
			total += count
			switch {
			case code >= 200 && code < 300:
				s2xx += count
			case code >= 300 && code < 400:
				s3xx += count
			case code >= 400 && code < 500:
				s4xx += count
			case code >= 500 && code < 600:
				s5xx += count
			}
		}

		p50 := computePercentile(acc.latencyBuckets, 0.50)
		p95 := computePercentile(acc.latencyBuckets, 0.95)
		p99 := computePercentile(acc.latencyBuckets, 0.99)

		// Resolve Prometheus route name to APISIX route object ID.
		// APISIX exports the route *name* in Prometheus labels, but
		// api_definitions stores the route *object ID* in apisix_route_ids.
		resolvedID, routeName := s.routeResolver.ResolveIn(acc.env, acc.routeName), acc.routeName
		if acc.byID {
			resolvedID, routeName = acc.routeName, s.routeResolver.ReverseLookupIn(acc.env, acc.routeName)
		}

		rows = append(rows, model.MetricsRow{
			Ts:               now,
			EnvironmentID:    acc.env,
			RouteID:          resolvedID,
			RouteName:        routeName,
			ConsumerName:     acc.consumerName,
			RequestsTotal:    total,
			Status2xx:        s2xx,
			Status3xx:        s3xx,
			Status4xx:        s4xx,
			Status5xx:        s5xx,
			LatencySum:       acc.latencySum,
			LatencyCount:     acc.latencyCount,
			LatencyP50:       p50,
			LatencyP95:       p95,
			LatencyP99:       p99,
			BandwidthIngress: acc.bandwidthIn,
			BandwidthEgress:  acc.bandwidthOut,
		})
	}

	return rows
}

// computePercentile implements Prometheus-compatible histogram_quantile using linear interpolation.
func computePercentile(buckets map[float64]int, q float64) float64 {
	if len(buckets) == 0 {
		return 0
	}

	// Sort bucket boundaries
	boundaries := make([]float64, 0, len(buckets))
	for b := range buckets {
		boundaries = append(boundaries, b)
	}
	sort.Float64s(boundaries)

	// Total count from +Inf bucket
	total := 0
	for _, b := range boundaries {
		if math.IsInf(b, 1) {
			total = buckets[b]
			break
		}
	}
	if total == 0 {
		return 0
	}

	rank := q * float64(total)

	// Walk sorted buckets to find the one containing our rank
	prevBound := 0.0
	prevCount := 0
	for _, bound := range boundaries {
		if math.IsInf(bound, 1) {
			break
		}
		count := buckets[bound]
		if float64(count) >= rank {
			// Linear interpolation within this bucket
			fraction := (rank - float64(prevCount)) / float64(count-prevCount)
			if count == prevCount {
				return prevBound
			}
			return prevBound + (bound-prevBound)*fraction
		}
		prevBound = bound
		prevCount = count
	}

	// If we get here, return the last finite boundary
	for i := len(boundaries) - 1; i >= 0; i-- {
		if !math.IsInf(boundaries[i], 1) {
			return boundaries[i]
		}
	}
	return 0
}

func getLabelValue(labels []*dto.LabelPair, name string) string {
	for _, lp := range labels {
		if lp.GetName() == name {
			return lp.GetValue()
		}
	}
	return ""
}

// counterKey builds a unique key for delta computation.
func counterKey(parts ...string) string {
	return strings.Join(parts, "|")
}
