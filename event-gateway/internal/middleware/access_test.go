// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/repository"
)

const testKey = "0123456789abcdef0123456789abcdef"

func rule(api uuid.UUID, consumer string, produce, consume, stream bool) model.EventApiPermission {
	return model.EventApiPermission{
		ID: uuid.New(), EventApiID: api, ConsumerName: consumer,
		CanProduce: produce, CanConsume: consume, CanStream: stream,
	}
}

func TestCheckDecisions(t *testing.T) {
	open, restricted := uuid.New(), uuid.New()
	a := NewAccess(testKey, zap.NewNop())
	a.Load([]model.EventApiPermission{
		rule(restricted, "alice", true, false, true),
		rule(restricted, "bob", false, true, false),
	})

	cases := []struct {
		name     string
		api      uuid.UUID
		consumer string
		action   Action
		status   int
	}{
		{"no rules, anonymous", open, "", ActionProduce, 0},
		{"no rules, any consumer", open, "mallory", ActionStream, 0},
		{"rules, anonymous", restricted, "", ActionConsume, http.StatusUnauthorized},
		{"rules, consumer not listed", restricted, "mallory", ActionProduce, http.StatusForbidden},
		{"alice produce", restricted, "alice", ActionProduce, 0},
		{"alice consume", restricted, "alice", ActionConsume, http.StatusForbidden},
		{"alice stream", restricted, "alice", ActionStream, 0},
		{"bob produce", restricted, "bob", ActionProduce, http.StatusForbidden},
		{"bob consume", restricted, "bob", ActionConsume, 0},
		{"bob stream", restricted, "bob", ActionStream, http.StatusForbidden},
		{"names are exact", restricted, "Alice", ActionProduce, http.StatusForbidden},
	}
	for _, c := range cases {
		err := a.Check(c.api, c.consumer, c.action)
		got := 0
		if err != nil {
			got = err.Status
		}
		if got != c.status {
			t.Errorf("%s: status %d, want %d (%v)", c.name, got, c.status, err)
		}
	}
}

func TestCheckBeforeLoadRefuses(t *testing.T) {
	a := NewAccess(testKey, zap.NewNop())
	err := a.Check(uuid.New(), "", ActionProduce)
	if err == nil || err.Status != http.StatusServiceUnavailable {
		t.Fatalf("before the rules are loaded: %v, want 503", err)
	}
	a.Load(nil)
	if err := a.Check(uuid.New(), "", ActionProduce); err != nil {
		t.Fatalf("after loading no rules: %v", err)
	}
}

func TestLoadReplacesRules(t *testing.T) {
	api := uuid.New()
	a := NewAccess(testKey, zap.NewNop())
	a.Load([]model.EventApiPermission{rule(api, "alice", true, true, true)})
	if err := a.Check(api, "bob", ActionProduce); err == nil {
		t.Fatal("bob allowed while only alice is listed")
	}
	a.Load([]model.EventApiPermission{rule(api, "bob", true, true, true)})
	if err := a.Check(api, "bob", ActionProduce); err != nil {
		t.Fatalf("bob after reload: %v", err)
	}
	if err := a.Check(api, "alice", ActionProduce); err == nil {
		t.Fatal("alice kept after her rule was removed")
	}
	a.Load(nil)
	if err := a.Check(api, "", ActionProduce); err != nil {
		t.Fatalf("all rules removed: %v", err)
	}
}

// serve runs the gate, the resolver stand-in and Require(action) like the
// router does, and returns the response and the consumer the handler saw.
func serve(t *testing.T, a *Access, api *repository.EventApiWithConnection, action Action, h http.Header) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var seen string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = ConsumerFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
	resolve := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), CtxKeyEventAPI, api)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
	handler := a.Gate(resolve(a.Require(action)(next)))
	req := httptest.NewRequest(http.MethodPost, "/topics/orders/produce", nil)
	for k, v := range h {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec, seen
}

func errorBody(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type %q", ct)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Message == "" || body.Error.Code == "" {
		t.Fatalf("body %q is not a JSON error", rec.Body.String())
	}
	return body.Error.Message
}

func TestGateRequiresTheGatewayKey(t *testing.T) {
	api := &repository.EventApiWithConnection{}
	api.ID = uuid.New()
	a := NewAccess(testKey, zap.NewNop())
	a.Load(nil)

	for name, h := range map[string]http.Header{
		"no key":    {},
		"wrong key": {"X-Fuseone-Event-Gateway-Key": {"0123456789abcdef0123456789abcdeX"}},
		"prefix":    {"X-Fuseone-Event-Gateway-Key": {testKey[:16]}},
		"longer":    {"X-Fuseone-Event-Gateway-Key": {testKey + "0"}},
		"unresolved reference": {
			"X-Fuseone-Event-Gateway-Key": {"$ENV://FUSEONE_EVENT_GATEWAY_KEY"},
		},
	} {
		rec, _ := serve(t, a, api, ActionProduce, h)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, rec.Code)
		}
		errorBody(t, rec)
	}

	rec, _ := serve(t, a, api, ActionProduce, http.Header{"X-Fuseone-Event-Gateway-Key": {testKey}})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("right key: %d %s", rec.Code, rec.Body.String())
	}
}

func TestConsumerComesFromTheGatewayHeaderOnly(t *testing.T) {
	api := &repository.EventApiWithConnection{}
	api.ID = uuid.New()
	a := NewAccess(testKey, zap.NewNop())
	a.Load([]model.EventApiPermission{rule(api.ID, "alice", true, true, true)})
	key := http.Header{"X-Fuseone-Event-Gateway-Key": {testKey}}

	with := func(extra http.Header) http.Header {
		h := key.Clone()
		for k, v := range extra {
			h[k] = v
		}
		return h
	}

	rec, seen := serve(t, a, api, ActionProduce, with(http.Header{"X-Consumer-Username": {"alice"}}))
	if rec.Code != http.StatusNoContent || seen != "alice" {
		t.Fatalf("alice: %d, consumer %q", rec.Code, seen)
	}

	// The header the previous version read identifies nobody.
	rec, _ = serve(t, a, api, ActionProduce, with(http.Header{"X-Consumer-Name": {"alice"}}))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("X-Consumer-Name: %d, want 401", rec.Code)
	}
	errorBody(t, rec)

	rec, _ = serve(t, a, api, ActionProduce, with(http.Header{"X-Consumer-Username": {"mallory"}}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("mallory: %d, want 403", rec.Code)
	}
	errorBody(t, rec)

	// Without the key, a consumer header gets nobody in.
	rec, _ = serve(t, a, api, ActionProduce, http.Header{"X-Consumer-Username": {"alice"}})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("alice without the key: %d, want 401", rec.Code)
	}
}

func TestRequireBeforeLoadAnswers503(t *testing.T) {
	api := &repository.EventApiWithConnection{}
	api.ID = uuid.New()
	a := NewAccess(testKey, zap.NewNop())
	rec, _ := serve(t, a, api, ActionStream, http.Header{"X-Fuseone-Event-Gateway-Key": {testKey}})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d, want 503", rec.Code)
	}
	errorBody(t, rec)
}

// A stream ends when a rule change takes the right to stream away, and
// goes on through changes that keep it.
func TestStreamContextEndsWhenAccessIsRevoked(t *testing.T) {
	api := &repository.EventApiWithConnection{}
	api.ID = uuid.New()
	a := NewAccess(testKey, zap.NewNop())
	a.Load([]model.EventApiPermission{rule(api.ID, "alice", false, false, true)})

	started := make(chan context.Context)
	done := make(chan struct{})
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- r.Context()
		<-r.Context().Done()
		close(done)
	})
	resolve := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), CtxKeyEventAPI, api)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
	h := a.Gate(resolve(a.Require(ActionStream)(next)))
	req := httptest.NewRequest(http.MethodGet, "/topics/orders/stream", nil)
	req.Header.Set("X-Fuseone-Event-Gateway-Key", testKey)
	req.Header.Set("X-Consumer-Username", "alice")
	go h.ServeHTTP(httptest.NewRecorder(), req)

	ctx := <-started
	// A change that keeps alice's stream right.
	a.Load([]model.EventApiPermission{
		rule(api.ID, "alice", true, false, true),
		rule(api.ID, "bob", true, true, true),
	})
	select {
	case <-ctx.Done():
		t.Fatal("stream ended on a change that keeps it")
	case <-time.After(50 * time.Millisecond):
	}

	a.Load([]model.EventApiPermission{rule(api.ID, "alice", true, false, false)})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream still open after its right was removed")
	}
}

// Short requests do not watch the rules.
func TestProduceDoesNotWatch(t *testing.T) {
	api := &repository.EventApiWithConnection{}
	api.ID = uuid.New()
	a := NewAccess(testKey, zap.NewNop())
	a.Load(nil)
	rec, _ := serve(t, a, api, ActionProduce, http.Header{"X-Fuseone-Event-Gateway-Key": {testKey}})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("%d", rec.Code)
	}
	if n := a.watchers(); n != 0 {
		t.Fatalf("%d watchers after a produce", n)
	}
}
