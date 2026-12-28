// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/handler"
	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/schema"
)

type topicDeps struct {
	apis           egmw.EventAPILookup
	access         *egmw.Access
	collector      *metrics.Collector
	validator      *schema.Validator
	sseKeepAliveMs int
	logger         *zap.Logger
}

// mountTopics serves the Event APIs' endpoints. fuseone-gw publishes them
// (see the backend's EventApiDeployer) and adds the key every request needs.
func mountTopics(r chi.Router, d topicDeps) {
	r.Route("/topics/{topic}", func(r chi.Router) {
		r.Use(d.access.Gate)
		r.Use(egmw.TopicResolver(d.apis))
		r.With(d.access.Require(egmw.ActionProduce)).Post("/produce", handler.NewProduceHandler(d.collector, d.validator).Handle)
		r.With(d.access.Require(egmw.ActionConsume)).Post("/consume", handler.NewConsumeHandler(d.collector).Handle)
		r.With(d.access.Require(egmw.ActionStream)).Get("/stream", handler.NewStreamHandler(d.sseKeepAliveMs, d.collector, d.logger).Handle)
		r.With(d.access.Require(egmw.ActionStream)).Get("/ws", handler.NewWebSocketHandler(d.collector, d.access, d.logger).Handle)
	})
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
