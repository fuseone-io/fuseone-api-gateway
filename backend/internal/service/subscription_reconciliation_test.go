// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// Suspend while the Admin API is unavailable. It recovers before the
// next transition and before the background worker's first retry.
func suspendWithReleasePending(t *testing.T, s *subSetup, sub *model.Subscription, env uuid.UUID) {
	t.Helper()
	clients := s.svc.clients.(adminClients)
	old := clients[env]
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	clients[env] = NewAPISIXClient(&config.APISIXConfig{AdminURL: down.URL}, zap.NewNop())
	got, err := s.svc.Suspend(context.Background(), sub.ID)
	clients[env] = old
	var sync *PlanSyncError
	if !errors.As(err, &sync) || !sync.Releasing || got == nil || got.Status != model.SubscriptionSuspended {
		t.Fatalf("expected a suspended subscription with a pending release, got %v, %v", got, err)
	}
}

func TestSubscriptionPendingReleaseAndNextGrant(t *testing.T) {
	for _, mode := range []string{"reactivate", "another_subscription", "changed_targets"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s := newSubSetup(t)
			api := s.api(t)
			first := s.approve(t, api, "gold")
			suspendWithReleasePending(t, s, first, s.def)
			if got := s.defAdmin.group("alice"); got != "gold" {
				t.Fatalf("bad setup, group=%v", got)
			}
			active := first
			if mode == "another_subscription" {
				active = s.approve(t, s.api(t), "gold")
			} else {
				if mode == "changed_targets" {
					if _, err := s.deploys.Upsert(ctx, api, s.prod, "svc", []string{"r"}, json.RawMessage(`{}`), nil); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := s.svc.Reactivate(ctx, first.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.svc.RetryReleases(ctx); err != nil {
				t.Fatal(err)
			}
			if mode == "changed_targets" {
				if got := s.prd.group("alice"); got != "gold" {
					t.Fatalf("missing production plan: %v", got)
				}
				if got := s.defAdmin.group("alice"); got != nil {
					t.Fatalf("old default plan survived reactivation and retry: %v", got)
				}
			} else if got := s.defAdmin.group("alice"); got != "gold" {
				t.Fatalf("retry removed the plan of the active subscription: %v", got)
			}
			if _, err := s.svc.Revoke(ctx, active.ID, ""); err != nil {
				t.Fatal(err)
			}
			if err := s.svc.RetryReleases(ctx); err != nil {
				t.Fatal(err)
			}
			if got := s.defAdmin.group("alice"); got != nil {
				t.Fatalf("plan survived final revocation and retry: %v", got)
			}
		})
	}
}

func TestSubscriptionAmbiguousAdminWriteIsReconciled(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	clients := s.svc.clients.(adminClients)
	old := clients[s.prod]
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.prd.ServeHTTP(w, r)
			return
		}
		// Upstream committed the change, but its response was lost.
		s.prd.ServeHTTP(httptest.NewRecorder(), r)
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	defer proxy.Close()
	clients[s.prod] = NewAPISIXClient(&config.APISIXConfig{AdminURL: proxy.URL}, zap.NewNop())
	var user uuid.UUID
	if err := s.pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	sub, err := s.svc.Create(ctx, &model.CreateSubscriptionRequest{ConsumerUsername: "alice", ApiDefinitionID: s.api(t, s.prod), PlanID: "gold"}, user)
	if err != nil {
		t.Fatal(err)
	}
	approved, err := s.svc.Approve(ctx, sub.ID, user)
	clients[s.prod] = old
	if approved == nil || approved.Status != model.SubscriptionActive {
		t.Fatalf("approval did not run: %v, %v", approved, err)
	}
	if got := s.prd.group("alice"); got != "gold" {
		t.Fatalf("expected committed write, group=%v", got)
	}
	if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.prd.group("alice"); got != nil {
		t.Fatalf("plan from timed-out PUT survived successful revocation: %v", got)
	}
}

func TestSubscriptionPendingReleaseOnGatewayReactivation(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	repo := repository.NewGatewayConfigRepository(s.pool)
	storePut(t, repo, s.prod, "consumers", "alice", `{"username":"alice"}`)
	storePut(t, repo, s.prod, "consumer_groups", "gold", `{"id":"gold","plugins":{}}`)
	clients := s.svc.clients.(adminClients)
	client := NewStoreAdminClient(repo, s.prod, nil, zap.NewNop())
	clients[s.prod] = client
	sub := s.approve(t, s.api(t, s.prod), "gold")
	// The environment client is unavailable for just the suspension.
	clients[s.prod] = nil
	_, err := s.svc.Suspend(ctx, sub.ID)
	var sync *PlanSyncError
	if !errors.As(err, &sync) || !sync.Releasing {
		t.Fatalf("expected failed release, got %v", err)
	}
	clients[s.prod] = client
	if _, err := s.svc.Reactivate(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	raw, found, err := repo.Get(ctx, s.prod, "consumers", "alice")
	if err != nil || !found {
		t.Fatalf("missing consumer: %v", err)
	}
	var consumer map[string]any
	if err := json.Unmarshal(raw, &consumer); err != nil {
		t.Fatal(err)
	}
	if got := consumer["group_id"]; got != nil {
		t.Fatalf("gateway plan survived revocation and retry: %v", got)
	}
}

func TestSubscriptionPendingReleaseSurvivesAPIDeletion(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	api := s.api(t)
	sub := s.approve(t, api, "gold")
	suspendWithReleasePending(t, s, sub, s.def)
	// An API with no deployments can be deleted through the normal service.
	repo := repository.NewApiDefinitionRepository(s.pool)
	defs := NewApiDefinitionService(repo, s.deploys, nil, nil, zap.NewNop())
	deleteErr := defs.Delete(ctx, api)
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.defAdmin.group("alice"); got != nil {
		t.Fatalf("release lost on API deletion: group=%v, delete error=%v", got, deleteErr)
	}
	// Rejecting deletion until releases are complete is also safe.
	if deleteErr != nil {
		if err := defs.Delete(ctx, api); err != nil {
			t.Fatalf("deletion after release: %v", err)
		}
	}
}
