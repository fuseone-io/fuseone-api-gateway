// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
)

const (
	// HeaderGatewayKey carries the key fuseone-gw adds to every request of
	// an Event API route (see the backend's EventApiDeployer).
	HeaderGatewayKey = "X-Fuseone-Event-Gateway-Key"
	// HeaderConsumer is the consumer fuseone-gw authenticated. It removes
	// the header a client sends, so it is trusted only with the key.
	HeaderConsumer = "X-Consumer-Username"
)

// Action is what a request does with an Event API's topic.
type Action string

const (
	ActionProduce Action = "produce"
	ActionConsume Action = "consume"
	ActionStream  Action = "stream"
)

// Denied is a refused request: the HTTP status and the message.
type Denied struct {
	Status int
	Msg    string
}

func (d *Denied) Error() string { return d.Msg }

// Access enforces the Event APIs' access rules. An Event API without
// rules is open to every request fuseone-gw lets through; one with rules
// takes only the consumers listed, each for the actions its rule allows.
type Access struct {
	key    [sha256.Size]byte
	hasKey bool
	logger *zap.Logger

	mu     sync.RWMutex
	loaded bool
	rules  map[uuid.UUID]map[string]model.EventApiPermission
	// changed is closed, and replaced, when the rules change.
	changed chan struct{}

	nwatch atomic.Int64
}

// NewAccess takes the key fuseone-gw sends. Without one, every request is
// refused. Every request is also refused until the rules are loaded.
func NewAccess(key string, logger *zap.Logger) *Access {
	return &Access{
		key:     sha256.Sum256([]byte(key)),
		hasKey:  key != "",
		logger:  logger,
		changed: make(chan struct{}),
	}
}

// Load replaces the rules.
func (a *Access) Load(perms []model.EventApiPermission) {
	rules := make(map[uuid.UUID]map[string]model.EventApiPermission)
	for _, p := range perms {
		byConsumer := rules[p.EventApiID]
		if byConsumer == nil {
			byConsumer = make(map[string]model.EventApiPermission)
			rules[p.EventApiID] = byConsumer
		}
		byConsumer[p.ConsumerName] = p
	}
	a.mu.Lock()
	a.rules = rules
	a.loaded = true
	close(a.changed)
	a.changed = make(chan struct{})
	a.mu.Unlock()
	a.logger.Info("access rules loaded", zap.Int("count", len(perms)))
}

// Loaded says whether the rules have been loaded once.
func (a *Access) Loaded() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.loaded
}

// Check says whether consumer ("" for none) may do action on the Event API.
func (a *Access) Check(api uuid.UUID, consumer string, action Action) *Denied {
	d, _ := a.check(api, consumer, action)
	return d
}

// check is Check, and the channel closed on the next change of the rules.
func (a *Access) check(api uuid.UUID, consumer string, action Action) (*Denied, <-chan struct{}) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.loaded {
		return &Denied{http.StatusServiceUnavailable, "access rules are not loaded yet"}, a.changed
	}
	byConsumer := a.rules[api]
	if len(byConsumer) == 0 {
		return nil, a.changed
	}
	if consumer == "" {
		return &Denied{http.StatusUnauthorized, "authentication required"}, a.changed
	}
	p, ok := byConsumer[consumer]
	if !ok {
		return &Denied{http.StatusForbidden, "access denied"}, a.changed
	}
	var allowed bool
	switch action {
	case ActionProduce:
		allowed = p.CanProduce
	case ActionConsume:
		allowed = p.CanConsume
	case ActionStream:
		allowed = p.CanStream
	}
	if !allowed {
		return &Denied{http.StatusForbidden, string(action) + " not permitted"}, a.changed
	}
	return nil, a.changed
}

type consumerKey struct{}

// ConsumerFromContext is the consumer of a request that passed Gate, ""
// for none.
func ConsumerFromContext(ctx context.Context) string {
	c, _ := ctx.Value(consumerKey{}).(string)
	return c
}

// Gate takes only requests that carry the key, and puts their consumer in
// the context.
func (a *Access) Gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get(HeaderGatewayKey)))
		if !a.hasKey || subtle.ConstantTimeCompare(got[:], a.key[:]) != 1 {
			a.logger.Warn("request without the API Gateway key refused",
				zap.String("path", r.URL.Path), zap.String("remote", r.RemoteAddr))
			WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		r.Header.Del(HeaderGatewayKey)
		ctx := context.WithValue(r.Context(), consumerKey{}, r.Header.Get(HeaderConsumer))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Require refuses a request whose consumer may not do action on the Event
// API in its context. A stream's context ends when a change of the rules
// takes the right away.
func (a *Access) Require(action Action) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			api := EventAPIFromContext(r.Context())
			if api == nil {
				WriteError(w, http.StatusInternalServerError, "event api not resolved")
				return
			}
			consumer := ConsumerFromContext(r.Context())
			d, changed := a.check(api.ID, consumer, action)
			if d != nil {
				WriteError(w, d.Status, d.Msg)
				return
			}
			if action != ActionStream {
				next.ServeHTTP(w, r)
				return
			}
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			a.nwatch.Add(1)
			go a.watch(ctx, cancel, changed, api.ID, consumer)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func (a *Access) watch(ctx context.Context, cancel context.CancelFunc, changed <-chan struct{}, api uuid.UUID, consumer string) {
	defer a.nwatch.Add(-1)
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			var d *Denied
			if d, changed = a.check(api, consumer, ActionStream); d != nil {
				a.logger.Info("stream ended: access rules changed",
					zap.String("event_api_id", api.String()), zap.String("consumer", consumer))
				cancel()
				return
			}
		}
	}
}

// watchers is the number of streams watching the rules.
func (a *Access) watchers() int { return int(a.nwatch.Load()) }

// errorCodes name the errors by status.
var errorCodes = map[int]string{
	http.StatusBadRequest:            "invalid_request",
	http.StatusUnauthorized:          "unauthorized",
	http.StatusForbidden:             "forbidden",
	http.StatusNotFound:              "not_found",
	http.StatusMethodNotAllowed:      "method_not_allowed",
	http.StatusConflict:              "conflict",
	http.StatusUpgradeRequired:       "upgrade_required",
	http.StatusRequestEntityTooLarge: "payload_too_large",
	http.StatusUnprocessableEntity:   "schema_validation_failed",
	http.StatusInternalServerError:   "internal_error",
	http.StatusNotImplemented:        "not_supported",
	http.StatusBadGateway:            "broker_error",
	http.StatusServiceUnavailable:    "unavailable",
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// WriteError answers status with {"error": {"code", "message"}}; the code
// names the status.
func WriteError(w http.ResponseWriter, status int, msg string) {
	code, ok := errorCodes[status]
	if !ok {
		code = "error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]apiError{"error": {Code: code, Message: msg}})
}
