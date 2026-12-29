// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

func TestPortalOwnerDisabled(t *testing.T) {
	ctx := context.Background()
	s := newPortalSetup(t)
	sub := s.approved(s.ana)
	k := s.issue(sub, s.ana)
	other := s.issue(s.approved(s.bruno), s.bruno)
	console := &model.Subscription{ConsumerUsername: "operator-app", ApiDefinitionID: s.api, PlanID: "gold", Status: model.SubscriptionActive, RequestedBy: &s.ana}
	if err := s.subs.Create(ctx, console); err != nil {
		t.Fatal(err)
	}
	s.poolExec("UPDATE users SET is_active=false WHERE id=$1", s.ana)
	got, err := s.subs.GetByID(ctx, sub.ID)
	if err != nil || got == nil || got.Status != model.SubscriptionSuspended {
		t.Fatalf("disabling the owner should suspend the subscription: %+v, %v", got, err)
	}
	cred, err := s.subs.PortalCredential(ctx, sub.ID)
	if err != nil || cred == nil || !cred.Dirty || cred.KeySealed != "" || cred.KeyIssuedAt != nil {
		t.Fatal("retire the key and queue cleanup with the account change")
	}
	if _, err := s.svc.Reactivate(ctx, sub.ID); err == nil {
		t.Fatal("reactivated for an inactive user")
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if len(s.holders(k.Key)) != 0 || len(s.holders(other.Key)) != 2 {
		t.Fatal("only the disabled owner's consumers should be gone")
	}
	if got, err := s.subs.GetByID(ctx, console.ID); err != nil || got == nil || got.Status != model.SubscriptionActive {
		t.Fatal("changed a console subscription")
	}
	s.poolExec("UPDATE users SET is_active=true WHERE id=$1", s.ana)
	if _, err := s.svc.IssueKey(ctx, sub.ID, s.ana); err == nil {
		t.Fatal("account change reactivated a subscription")
	}
	if _, err := s.svc.Reactivate(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if len(s.holders(k.Key)) != 0 {
		t.Fatal("old key reinstated")
	}
	if len(s.holders(s.issue(sub, s.ana).Key)) != 2 {
		t.Fatal("new key not provisioned")
	}
}

func TestPortalOwnerAlreadySuspended(t *testing.T) {
	ctx := context.Background()
	s := newPortalSetup(t)
	sub := s.approved(s.ana)
	k := s.issue(sub, s.ana)
	if _, err := s.svc.Suspend(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	s.poolExec("UPDATE users SET is_active=false WHERE id=$1", s.ana)
	s.poolExec("UPDATE users SET is_active=true WHERE id=$1", s.ana)
	if _, err := s.svc.Reactivate(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if len(s.holders(k.Key)) != 0 {
		t.Fatal("account deactivation left the previous key on a manually suspended subscription")
	}
}

func TestPortalDisabledOwnerAndPendingRequests(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.subscribe(s.ana, "gold")
	s.poolExec("UPDATE users SET is_active=false WHERE id IN ($1,$2)", s.ana, s.bruno)
	if _, err := s.svc.Approve(ctx, sub.ID, s.admin); err == nil {
		t.Error("approved for a disabled owner")
	}
	if _, err := s.svc.SubscribeFromPortal(ctx, s.api, "gold", "", s.bruno); err == nil {
		t.Error("new subscription for a disabled owner")
	}
}

func TestPortalRemovedOwner(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.approved(s.ana)
	k := s.issue(sub, s.ana)
	if err := repository.NewUserRepository(s.pool).Delete(ctx, s.ana); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.subs.GetByID(ctx, sub.ID)
	if err != nil || got == nil || got.Status != model.SubscriptionRevoked || got.RevokedAt == nil || got.RequestedBy != nil {
		t.Fatalf("expected revoked subscription after owner removal, got %+v, %v", got, err)
	}
	if len(s.holders(k.Key)) != 0 {
		t.Fatal("consumer still present")
	}
}

func TestPortalRecoversAfterSealingKeyRestored(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.approved(s.ana)
	k := s.issue(sub, s.ana)
	crypto := s.svc.crypto
	s.svc.WithPortalKeys(nil)
	if err := s.subs.MarkPortalCredential(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if len(s.holders(k.Key)) != 0 {
		t.Fatal("consumer present without the sealing key")
	}
	s.svc.WithPortalKeys(crypto)
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(s.holders(k.Key)); n != 2 {
		t.Fatalf("after recovery got %d consumers, want both published environments", n)
	}
}

func TestPortalProfileCountsIssuedKeys(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	profile := repository.NewPortalRepository(s.pool)
	sub := s.approved(s.ana)
	check := func(keys int) {
		t.Helper()
		p, err := profile.GetDeveloperProfile(ctx, s.ana)
		if err != nil || p == nil {
			t.Fatal(err)
		}
		if p.TotalAPIKeys != keys || p.ActiveSubscriptions != 1 {
			t.Errorf("got %d active, %d keys, want 1 active, %d keys", p.ActiveSubscriptions, p.TotalAPIKeys, keys)
		}
	}
	check(0)
	s.issue(sub, s.ana)
	check(1)
	s.issue(sub, s.ana)
	check(1)
}

func TestPortalOwnerMustChooseAnOfferedPlanOnReactivation(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.approved(s.ana)
	if _, err := s.svc.Suspend(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	s.offer(s.api, "silver")
	if _, err := s.svc.Reactivate(ctx, sub.ID); err == nil {
		t.Error("reactivated on a plan the API stopped offering")
	}
}
