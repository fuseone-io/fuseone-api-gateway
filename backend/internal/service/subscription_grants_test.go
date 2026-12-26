// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

func TestSubscriptionReleasesOnlyRecordedGrants(t *testing.T) {
	for _, mode := range []string{"first_deploy", "consumer_created_later", "already_suspended"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s := newSubSetup(t)
			var sub *model.Subscription
			switch mode {
			case "first_deploy":
				api := s.api(t)
				sub = s.approve(t, api, "gold")
				if _, err := s.deploys.Upsert(ctx, api, s.prod, "svc", []string{"r"}, json.RawMessage(`{}`), nil); err != nil {
					t.Fatal(err)
				}
			case "consumer_created_later":
				delete(s.prd.consumers, "alice")
				sub = s.approve(t, s.api(t, s.prod), "gold")
			case "already_suspended":
				sub = s.approve(t, s.api(t, s.prod), "gold")
				s.suspend(t, sub)
			}
			envs, err := s.subs.GrantedEnvironments(ctx, sub.ID)
			if err != nil || slices.Contains(envs, s.prod) {
				t.Fatalf("unexpected production grant: %v, %v", envs, err)
			}
			// A local operator assigns the same group independently.
			s.prd.mu.Lock()
			s.prd.consumers["alice"] = map[string]any{"username": "alice", "group_id": "gold"}
			s.prd.mu.Unlock()
			if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
				t.Fatal(err)
			}
			if got := s.prd.group("alice"); got != "gold" {
				t.Fatalf("removed a group this subscription did not grant in production: %v", got)
			}
			if got := s.defAdmin.group("alice"); got != nil {
				t.Fatalf("did not release the default grant: %v", got)
			}
		})
	}
}

func TestSubscriptionSharedGrantEndsAfterTargetChange(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	a := s.api(t)
	first := s.approve(t, a, "gold")
	other := s.approve(t, s.api(t), "gold")
	s.suspend(t, first)
	if got := s.defAdmin.group("alice"); got != "gold" {
		t.Fatalf("shared plan removed: %v", got)
	}
	if _, err := s.deploys.Upsert(ctx, a, s.prod, "svc", []string{"r"}, json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.Reactivate(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.Revoke(ctx, other.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := s.defAdmin.group("alice"); got != nil {
		t.Fatalf("old default grant survived the last release: %v", got)
	}
	if got := s.prd.group("alice"); got != "gold" {
		t.Fatalf("missing production grant: %v", got)
	}
}

// Pause the reactivation immediately before or after its SQL update. A separate
// connection revokes the subscription after the service has read its state.
type revokeDuringReactivation struct {
	after, matched, done bool
	revoke               func()
}

func (r *revokeDuringReactivation) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	r.matched = !r.done && strings.Contains(q.SQL, "UPDATE subscriptions") && strings.Contains(q.SQL, "'active'")
	if r.matched && !r.after {
		r.done = true
		r.revoke()
	}
	return ctx
}

func (r *revokeDuringReactivation) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	if r.matched && r.after && !r.done {
		r.done = true
		r.revoke()
	}
}

func TestSubscriptionReactivationLosingToRevokeCannotGrant(t *testing.T) {
	for _, phase := range []string{"before_update", "after_update"} {
		t.Run(phase, func(t *testing.T) {
			// the bound is for the transitions: creating the database and
			// migrating it takes seconds of its own under -race
			s := newSubSetup(t)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			sub := s.approve(t, s.api(t, s.prod), "gold")
			s.suspend(t, sub)
			hook := &revokeDuringReactivation{after: phase == "after_update", revoke: func() {
				if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
					t.Fatal(err)
				}
			}}
			cfg := s.pool.Config()
			cfg.ConnConfig.Tracer = hook
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			replica := NewSubscriptionService(repository.NewSubscriptionRepository(pool), s.deploys, s.svc.envs, s.svc.clients, zap.NewNop())
			_, reactivateErr := replica.Reactivate(ctx, sub.ID)
			got, err := s.subs.GetByID(ctx, sub.ID)
			if err != nil || got == nil || !hook.done {
				t.Fatalf("transition did not run: %v", err)
			}
			envs, err := s.subs.GrantedEnvironments(ctx, sub.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != model.SubscriptionRevoked || s.prd.group("alice") != nil || len(envs) > 0 || (!hook.after && reactivateErr == nil) {
				t.Fatalf("status=%s, group=%v, grants=%d, Reactivate error=%v", got.Status, s.prd.group("alice"), len(envs), reactivateErr)
			}
		})
	}
}

func TestSubscriptionReleaseCanRecoverAfterAdminFailure(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	sub := s.approve(t, s.api(t, s.prod), "gold")
	clients := s.svc.clients.(adminClients)
	ok := clients[s.prod]
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	clients[s.prod] = NewAPISIXClient(&config.APISIXConfig{AdminURL: unavailable.URL}, zap.NewNop())
	_, firstErr := s.svc.Revoke(ctx, sub.ID, "")
	clients[s.prod] = ok
	_, retryErr := s.svc.Revoke(ctx, sub.ID, "")
	if got := s.prd.group("alice"); got != nil {
		t.Fatalf("plan still present after recovery: group=%v, first error=%v, retry error=%v", got, firstErr, retryErr)
	}
}

// Simulate an admin edit just after the old consumer was read. Use the
// production FuseOne Gateway adapter with a real PostgreSQL configuration store.
type concurrentConsumerStore struct {
	*repository.GatewayConfigRepository
	change func()
}

func (s *concurrentConsumerStore) beforeWrite() {
	if s.change != nil {
		f := s.change
		s.change = nil
		f()
	}
}

func (s *concurrentConsumerStore) Write(ctx context.Context, env uuid.UUID, w repository.Write) (int64, error) {
	s.beforeWrite()
	return s.GatewayConfigRepository.Write(ctx, env, w)
}

func (s *concurrentConsumerStore) Batch(ctx context.Context, env uuid.UUID, plan func(repository.BatchReader) ([]repository.Write, error)) (int64, error) {
	s.beforeWrite()
	return s.GatewayConfigRepository.Batch(ctx, env, plan)
}

func TestSubscriptionReleaseRespectsConcurrentGatewayEdits(t *testing.T) {
	for _, mode := range []string{"delete", "switch_group"} {
		t.Run(mode, func(t *testing.T) {
			s := newSubSetup(t)
			ctx := context.Background()
			repo := repository.NewGatewayConfigRepository(s.pool)
			store := &concurrentConsumerStore{GatewayConfigRepository: repo}
			storePut(t, repo, s.prod, "consumers", "alice", `{"username":"alice","desc":"original"}`)
			storePut(t, repo, s.prod, "consumer_groups", "gold", `{"id":"gold","plugins":{}}`)
			storePut(t, repo, s.prod, "consumer_groups", "silver", `{"id":"silver","plugins":{}}`)
			s.svc.clients.(adminClients)[s.prod] = NewStoreAdminClient(store, s.prod, nil, zap.NewNop())
			sub := s.approve(t, s.api(t, s.prod), "gold")
			v, found, err := repo.Get(ctx, s.prod, "consumers", "alice")
			if err != nil || !found || !strings.Contains(string(v), "gold") {
				t.Fatalf("approval failed: %s %v", v, err)
			}
			store.change = func() {
				if mode == "delete" {
					if _, err := repo.Delete(ctx, s.prod, "consumers", "alice"); err != nil {
						t.Fatal(err)
					}
				} else {
					storePut(t, repo, s.prod, "consumers", "alice", `{"username":"alice","group_id":"silver","desc":"edited"}`)
				}
			}
			if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
				t.Fatal(err)
			}
			v, found, err = repo.Get(ctx, s.prod, "consumers", "alice")
			if err != nil {
				t.Fatal(err)
			}
			if store.change != nil {
				t.Fatal("concurrent edit was not exercised")
			}
			if mode == "delete" && found {
				t.Fatal("recreated the consumer deleted during revocation")
			}
			if mode == "switch_group" && (!found || !strings.Contains(string(v), "silver") || !strings.Contains(string(v), "edited")) {
				t.Fatal("overwrote a concurrent switch to another group and the updated description")
			}
		})
	}
}

func TestSubscriptionAdminRefusalDoesNotLogConsumerCredentials(t *testing.T) {
	s := newSubSetup(t)
	s.prd.consumers["alice"]["plugins"] = map[string]any{"key-auth": map[string]any{"key": "test-only-marker"}}
	var log bytes.Buffer
	s.svc.logger = zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&log), zap.DebugLevel))
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.prd.ServeHTTP(w, r)
			return
		}
		var sent json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(APISIXErrorResponse{ErrorMsg: "rejected body " + string(sent)})
	}))
	defer admin.Close()
	s.svc.clients.(adminClients)[s.prod] = NewAPISIXClient(&config.APISIXConfig{AdminURL: admin.URL}, s.svc.logger)
	var user uuid.UUID
	ctx := context.Background()
	if err := s.pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	sub, err := s.svc.Create(ctx, &model.CreateSubscriptionRequest{ConsumerUsername: "alice", ApiDefinitionID: s.api(t, s.prod), PlanID: "gold"}, user)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.svc.Approve(ctx, sub.ID, user)
	if strings.Contains(log.String(), "test-only-marker") {
		t.Fatal("a consumer credential was copied into the application log")
	}
}
