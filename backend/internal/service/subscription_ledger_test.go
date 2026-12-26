// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

func approveLedgerPlan(t *testing.T, s *subSetup, plan string) (*model.Subscription, error) {
	t.Helper()
	ctx := context.Background()
	var user uuid.UUID
	if err := s.pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	sub, err := s.svc.Create(ctx, &model.CreateSubscriptionRequest{ConsumerUsername: "alice", ApiDefinitionID: s.api(t, s.prod), PlanID: plan}, user)
	if err != nil {
		t.Fatal(err)
	}
	return s.svc.Approve(ctx, sub.ID, user)
}

func TestSubscriptionLedgerRefusalKeepsStillActivePlan(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	repo := repository.NewGatewayConfigRepository(s.pool)
	storePut(t, repo, s.prod, "consumers", "alice", `{"username":"alice"}`)
	storePut(t, repo, s.prod, "consumer_groups", "gold", `{"id":"gold","plugins":{}}`)
	client := NewStoreAdminClient(repo, s.prod, nil, zap.NewNop())
	s.svc.clients.(adminClients)[s.prod] = client
	first := s.approve(t, s.api(t, s.prod), "gold")
	// The newer plan is missing in production. The older subscription
	// still requires gold in that same environment.
	second, err := approveLedgerPlan(t, s, "silver")
	var syncErr *PlanSyncError
	if second == nil || !errors.As(err, &syncErr) {
		t.Fatalf("expected rejected silver assignment: %v", err)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	active, err := s.subs.GetByID(ctx, first.ID)
	if err != nil || active == nil || active.Status != model.SubscriptionActive {
		t.Fatalf("older subscription no longer active: %v", err)
	}
	if group, found, err := client.store.consumerGroup(ctx, "alice"); err != nil || !found || group != "gold" {
		t.Fatalf("silver refused while gold is active: group=%q found=%v err=%v", group, found, err)
	}
	storePut(t, repo, s.prod, "consumer_groups", "silver", `{"id":"silver","plugins":{}}`)
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if group, found, err := client.store.consumerGroup(ctx, "alice"); err != nil || !found || group != "silver" {
		t.Fatalf("expected successful retry after silver became available: group=%q found=%v err=%v", group, found, err)
	}
}

// The APISIX adapter checks the current group again before PUT. When that
// read fails we know no write was sent, even on a 5xx response.
func TestSubscriptionLedgerFailedReadDoesNotClaimManualGroup(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	var reads, writes atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if reads.Add(1) == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		} else {
			writes.Add(1)
		}
		s.prd.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	clients := s.svc.clients.(adminClients)
	original := clients[s.prod]
	clients[s.prod] = NewAPISIXClient(&config.APISIXConfig{AdminURL: proxy.URL}, zap.NewNop())
	sub, err := approveLedgerPlan(t, s, "gold")
	clients[s.prod] = original
	var syncErr *PlanSyncError
	if sub == nil || !errors.As(err, &syncErr) || reads.Load() != 2 || writes.Load() != 0 {
		t.Fatalf("expected a failure before any write: reads=%d writes=%d err=%v", reads.Load(), writes.Load(), err)
	}
	s.prd.mu.Lock()
	s.prd.consumers["alice"]["group_id"] = "gold"
	s.prd.mu.Unlock()
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if group := s.prd.group("alice"); group != "gold" {
		t.Fatalf("revocation removed a manual group after zero PUTs at approval: group=%v", group)
	}
}

// Commit another transition after the desired plan was read, before the
// first store write. Model a second replica that exits after the UPDATE.
func TestSubscriptionLedgerVersionRetainsNewerRevocation(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	repo := repository.NewGatewayConfigRepository(s.pool)
	storePut(t, repo, s.prod, "consumers", "alice", `{"username":"alice"}`)
	storePut(t, repo, s.prod, "consumer_groups", "gold", `{"id":"gold","plugins":{}}`)
	store := &concurrentConsumerStore{GatewayConfigRepository: repo}
	store.change = func() {
		var id uuid.UUID
		if err := s.pool.QueryRow(ctx, "SELECT id FROM subscriptions WHERE consumer_username='alice' AND status='active'").Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := s.subs.SetRevoked(ctx, id, "", model.SubscriptionActive); err != nil {
			t.Fatal(err)
		}
	}
	client := NewStoreAdminClient(store, s.prod, nil, zap.NewNop())
	s.svc.clients.(adminClients)[s.prod] = client
	if _, err := approveLedgerPlan(t, s, "gold"); err != nil {
		t.Fatal(err)
	}
	if store.change != nil {
		t.Fatal("second transition not exercised")
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if group, found, err := client.store.consumerGroup(ctx, "alice"); err != nil || !found || group != "" {
		t.Fatalf("newer revocation lost: group=%q found=%v err=%v", group, found, err)
	}
	if pending, err := s.subs.HasUnsettled(ctx, "alice"); err != nil || pending {
		t.Fatalf("still pending after recovery: %v %v", pending, err)
	}
}
