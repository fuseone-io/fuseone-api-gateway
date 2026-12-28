// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"context"
	"net/http"

	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/go-chi/chi/v5"
)

type contextKey string

const CtxKeyEventAPI contextKey = "event_api"

// EventAPIFromContext retrieves the EventApiWithConnection from the request context.
func EventAPIFromContext(ctx context.Context) *repository.EventApiWithConnection {
	val, _ := ctx.Value(CtxKeyEventAPI).(*repository.EventApiWithConnection)
	return val
}

// EventAPILookup finds an Event API by its slug (service.ConfigManager).
type EventAPILookup interface {
	GetBySlug(slug string) (*repository.EventApiWithConnection, bool)
}

// TopicResolver resolves the {topic} URL param to an EventApi config from the ConfigManager.
// Returns 404 if the slug is unknown or the event API is not active.
func TopicResolver(configMgr EventAPILookup) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			slug := chi.URLParam(r, "topic")
			if slug == "" {
				WriteError(w, http.StatusBadRequest, "topic parameter required")
				return
			}

			eventAPI, ok := configMgr.GetBySlug(slug)
			if !ok {
				WriteError(w, http.StatusNotFound, "event api not found")
				return
			}

			if eventAPI.Status != "active" {
				WriteError(w, http.StatusNotFound, "event api is not active")
				return
			}

			ctx := context.WithValue(r.Context(), CtxKeyEventAPI, eventAPI)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
