// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/handler"
	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/schema"
)

// newHTTPRouter applies the same JSON errors to unmatched routes and
// methods as to requests that reach a handler.
func newHTTPRouter() *chi.Mux {
	router := chi.NewRouter()
	router.NotFound(func(w http.ResponseWriter, r *http.Request) {
		egmw.WriteError(w, http.StatusNotFound, "route not found")
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		// Keep the Allow header chi's default handler would have set.
		path := r.URL.RawPath
		if path == "" {
			path = r.URL.Path
		}
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if router.Match(chi.NewRouteContext(), method, path) {
				w.Header().Add("Allow", method)
			}
		}
		egmw.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
	})
	return router
}

type topicDeps struct {
	apis           egmw.EventAPILookup
	access         *egmw.Access
	collector      *metrics.Collector
	validator      *schema.Validator
	sseKeepAliveMs int
	// maxBody caps a produce body; maxConsume, the messages of a consume
	// call.
	maxBody    int64
	maxConsume int
	// wsMaxMessageBytes is the largest message a WebSocket client may send.
	wsMaxMessageBytes int
	logger            *zap.Logger
}

// mountTopics serves the Event APIs' endpoints. fuseone-gw publishes them
// (see the backend's EventApiDeployer) and adds the key every request needs.
func mountTopics(r chi.Router, d topicDeps) {
	r.Route("/topics/{topic}", func(r chi.Router) {
		r.Use(d.access.Gate)
		r.Use(egmw.TopicResolver(d.apis))
		r.With(d.access.Require(egmw.ActionProduce)).Post("/produce", handler.NewProduceHandler(d.collector, d.validator, d.maxBody).Handle)
		r.With(d.access.Require(egmw.ActionConsume)).Post("/consume", handler.NewConsumeHandler(d.collector, d.maxConsume, d.logger).Handle)
		r.With(d.access.Require(egmw.ActionStream)).Get("/stream", handler.NewStreamHandler(d.sseKeepAliveMs, d.collector, d.logger).Handle)
		r.Get("/ws", wsRoute(d))
	})
}

// wsRoute asks a session for the right to stream, or with mode=publish,
// which opens no consumer, for the right to produce. Each publish is
// checked again when it arrives.
func wsRoute(d topicDeps) http.HandlerFunc {
	ws := http.HandlerFunc(handler.NewWebSocketHandler(d.apis, d.collector, d.access, d.validator, d.wsMaxMessageBytes, d.logger).Handle)
	subscribe := d.access.Require(egmw.ActionStream)(ws)
	publish := d.access.Require(egmw.ActionProduce)(ws)
	return func(w http.ResponseWriter, r *http.Request) {
		modes, present := r.URL.Query()["mode"]
		switch {
		case !present:
			subscribe.ServeHTTP(w, r)
		case len(modes) == 1 && modes[0] == handler.WSModePublish:
			publish.ServeHTTP(w, r)
		default:
			egmw.WriteError(w, http.StatusBadRequest, `mode must be "publish" or left out`)
		}
	}
}

type opsDeps struct {
	token  string
	health *handler.Health
	// The operational handlers.
	reload                                http.HandlerFunc
	listGroups, describeGroup, resetGroup http.HandlerFunc
	logger                                *zap.Logger
}

// mountOps serves the probes, open to the kubelet and the container
// runtime, and the operational endpoints, for the backend only: they take
// its token (FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN). fuseone-gw publishes
// none of them.
func mountOps(r chi.Router, d opsDeps) {
	r.Get("/health", d.health.Ready)
	r.Get("/health/live", d.health.Live)
	r.Route("/internal", func(r chi.Router) {
		r.Use(egmw.InternalAuth(d.token, d.logger))
		r.Post("/reload", d.reload)
		r.Route("/event-apis/{id}/consumer-groups", func(r chi.Router) {
			r.Get("/", d.listGroups)
			r.Get("/{groupId}", d.describeGroup)
			r.Post("/{groupId}/reset", d.resetGroup)
		})
	})
}

// metricsRouter serves the Prometheus exposition at /metrics, on the
// metrics listener: no authentication, nothing else.
func metricsRouter(c *metrics.Collector, apis func() []metrics.APIInfo) http.Handler {
	r := chi.NewRouter()
	r.Method(http.MethodGet, "/metrics", metrics.Handler(c, apis))
	return r
}

// apiInfos names the Event APIs list returns, for the info metric.
func apiInfos(list func() []repository.EventApiWithConnection) func() []metrics.APIInfo {
	return func() []metrics.APIInfo {
		apis := list()
		out := make([]metrics.APIInfo, len(apis))
		for i, a := range apis {
			out[i] = metrics.APIInfo{ID: a.ID, Slug: a.Slug, ConnectionType: a.Connection.ConnectionType}
		}
		return out
	}
}

// loadAccessRules loads the access rules, retrying until it succeeds or ctx
// ends. Rules loaded before stay in force meanwhile.
func loadAccessRules(ctx context.Context, repo *repository.PermissionRepository, access *egmw.Access, logger *zap.Logger) {
	backoff := time.Second
	for {
		perms, err := repo.ListAll(ctx)
		if err == nil {
			access.Load(perms)
			return
		}
		logger.Error("loading access rules", zap.Error(err), zap.Duration("retry_in", backoff))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// coalesce runs fn in its own goroutine once per burst of signals: a signal
// while fn runs makes one more run. Signalling never blocks.
func coalesce(ctx context.Context, fn func()) (signal func()) {
	pending := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-pending:
				fn()
			}
		}
	}()
	return func() {
		select {
		case pending <- struct{}{}:
		default:
		}
	}
}
