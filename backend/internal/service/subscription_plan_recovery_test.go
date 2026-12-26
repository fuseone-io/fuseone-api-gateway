// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// A caller times out while another replica holds the reconciliation lock.
// If the revocation committed, the worker must be able to finish the job.
func TestSubscriptionRecoveryAfterRevokeTimeout(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	sub := s.approve(t, s.api(t, s.prod), "gold")
	holder := repository.NewSubscriptionRepository(s.pool)
	unlock, err := holder.LockGrants(ctx, "alice", s.prod)
	if err != nil {
		t.Fatal(err)
	}
	req, cancel := context.WithTimeout(ctx, time.Second)
	_, revokeErr := s.svc.Revoke(req, sub.ID, "")
	cancel()
	unlock()
	got, err := s.subs.GetByID(ctx, sub.ID)
	if err != nil || got == nil {
		t.Fatalf("reading subscription: %v", err)
	}
	if got.Status == model.SubscriptionActive && revokeErr != nil {
		// A design that rolls back the transition on timeout is safe too.
		return
	}
	if got.Status != model.SubscriptionRevoked {
		t.Fatalf("unexpected status: %s", got.Status)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if group := s.prd.group("alice"); group != nil {
		t.Fatalf("status=%s, revoke error=%v, group after retry=%v", got.Status, revokeErr, group)
	}
}

// No failure preceded this delete. The original grant had already settled.
func TestSubscriptionRecoveryAfterActiveAPIDeletion(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	api := s.api(t)
	sub := s.approve(t, api, "gold")
	defs := NewApiDefinitionService(repository.NewApiDefinitionRepository(s.pool), s.deploys, nil, nil, zap.NewNop())
	if err := defs.Delete(ctx, api); err != nil {
		// Refusing to delete until the active grant is released is safe.
		if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
			t.Fatal(err)
		}
		if err := defs.Delete(ctx, api); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if group := s.defAdmin.group("alice"); group != nil {
		t.Fatalf("API deleted, but its settled plan survived retry: %v", group)
	}
}

// The older plan disappears from the gateway while the newer one is in
// use. The attempted fallback fails. Neither subscription remains active
// after the second revocation, so the newer plan must come off.
func TestSubscriptionRecoveryAfterFailedFallback(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	repo := repository.NewGatewayConfigRepository(s.pool)
	storePut(t, repo, s.prod, "consumers", "alice", `{"username":"alice"}`)
	storePut(t, repo, s.prod, "consumer_groups", "gold", `{"id":"gold","plugins":{}}`)
	storePut(t, repo, s.prod, "consumer_groups", "silver", `{"id":"silver","plugins":{}}`)
	client := NewStoreAdminClient(repo, s.prod, nil, zap.NewNop())
	s.svc.clients.(adminClients)[s.prod] = client
	older := s.approve(t, s.api(t, s.prod), "gold")
	newer := s.approve(t, s.api(t, s.prod), "silver")
	if group, found, err := client.store.consumerGroup(ctx, "alice"); err != nil || !found || group != "silver" {
		t.Fatalf("expected silver before revocation: group=%q found=%v err=%v", group, found, err)
	}
	if err := client.Delete(ctx, "consumer_groups", "gold"); err != nil {
		t.Fatal(err)
	}
	got, err := s.svc.Revoke(ctx, newer.ID, "")
	var syncErr *PlanSyncError
	if (err != nil && !errors.As(err, &syncErr)) || got == nil || got.Status != model.SubscriptionRevoked {
		t.Fatalf("first revocation did not commit: %v", err)
	}
	if _, err := s.svc.Revoke(ctx, older.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if group, found, err := client.store.consumerGroup(ctx, "alice"); err != nil || !found || group != "" {
		t.Fatalf("both subscriptions revoked, group=%q found=%v err=%v", group, found, err)
	}
}

// On reactivation the previous grant was removed by the successful
// suspension. An outage on the initial read leaves no existing pending row.
func TestSubscriptionRecoveryAfterUnavailableFirstRead(t *testing.T) {
	s := newSubSetup(t)
	ctx := context.Background()
	sub := s.approve(t, s.api(t, s.prod), "gold")
	s.suspend(t, sub)
	clients := s.svc.clients.(adminClients)
	original := clients[s.prod]
	clients[s.prod] = nil
	got, err := s.svc.Reactivate(ctx, sub.ID)
	clients[s.prod] = original
	var syncErr *PlanSyncError
	if !errors.As(err, &syncErr) || got == nil || got.Status != model.SubscriptionActive {
		t.Fatalf("expected active subscription with failed sync: %v, %v", got, err)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if group := s.prd.group("alice"); group != "gold" {
		t.Fatalf("reactivation after recovery: group=%v, want gold", group)
	}
}

// A transition for an unrelated staging API must not undo an operator's
// choice in production, even if a previous managed grant exists there.
func TestSubscriptionRecoveryPreservesUnrelatedManualGroup(t *testing.T) {
	s := newSubSetup(t)
	ctx := context.Background()
	prod := s.approve(t, s.api(t, s.prod), "gold")
	staging := s.approve(t, s.api(t, s.staging), "gold")
	s.prd.mu.Lock()
	s.prd.consumers["alice"]["group_id"] = "silver"
	s.prd.mu.Unlock()
	if _, err := s.svc.Revoke(ctx, staging.ID, ""); err != nil {
		t.Fatal(err)
	}
	if group := s.prd.group("alice"); group != "silver" {
		t.Fatalf("staging revocation overwrote operator's production group with %v", group)
	}
	if _, err := s.svc.Revoke(ctx, prod.ID, ""); err != nil {
		t.Fatal(err)
	}
	if group := s.prd.group("alice"); group != "silver" {
		t.Fatalf("production revocation removed operator's group: %v", group)
	}
}

// An operator wins the store compare-and-set by assigning the very plan
// about to be granted. The failed CAS did not write that group.
func TestSubscriptionRecoveryDoesNotAdoptManualCASWinner(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	repo := repository.NewGatewayConfigRepository(s.pool)
	storePut(t, repo, s.prod, "consumers", "alice", `{"username":"alice"}`)
	storePut(t, repo, s.prod, "consumer_groups", "gold", `{"id":"gold","plugins":{}}`)
	store := &concurrentConsumerStore{GatewayConfigRepository: repo}
	store.change = func() {
		storePut(t, repo, s.prod, "consumers", "alice", `{"username":"alice","group_id":"gold","desc":"manual"}`)
	}
	client := NewStoreAdminClient(store, s.prod, nil, zap.NewNop())
	s.svc.clients.(adminClients)[s.prod] = client
	sub := s.approve(t, s.api(t, s.prod), "gold")
	if store.change != nil {
		t.Fatal("concurrent edit was not exercised")
	}
	if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if group, found, err := client.store.consumerGroup(ctx, "alice"); err != nil || !found || group != "gold" {
		t.Fatalf("revocation removed a manual group after a lost comparison: group=%q found=%v err=%v", group, found, err)
	}
}
