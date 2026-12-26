// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
)

func TestSubscriptionManualNoticeOnlyForTargetEnvironment(t *testing.T) {
	s := newSubSetup(t)
	s.approve(t, s.api(t, s.staging), "gold")
	s.stg.mu.Lock()
	s.stg.consumers["alice"]["group_id"] = "silver"
	s.stg.mu.Unlock()
	// The new API is deployed only in production. Its plan is applied there.
	sub, err := approveLedgerPlan(t, s, "gold")
	if sub == nil || sub.Status != model.SubscriptionActive || s.prd.group("alice") != "gold" {
		t.Fatalf("production plan was not granted: %v", err)
	}
	if s.stg.group("alice") != "silver" {
		t.Fatal("staging manual group was replaced")
	}
	if err != nil {
		t.Fatalf("unrelated staging group reported for production approval: %v", err)
	}
}

func TestSubscriptionManualNoticeOnApprovalAndReactivation(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	s.prd.mu.Lock()
	s.prd.consumers["alice"]["group_id"] = "silver"
	s.prd.mu.Unlock()
	expectNotice := func(sub *model.Subscription, err error) {
		t.Helper()
		var result *PlanSyncError
		if sub == nil || sub.Status != model.SubscriptionActive || !errors.As(err, &result) || len(result.Manual) != 1 || result.Manual[0] != s.prod || len(result.Failed) != 0 {
			t.Fatalf("expected a manual group warning only for production, got %+v, %v", result, err)
		}
	}
	sub, err := approveLedgerPlan(t, s, "gold")
	expectNotice(sub, err)
	s.suspend(t, sub)
	expectNotice(s.svc.Reactivate(ctx, sub.ID))
	if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if s.prd.group("alice") != "silver" {
		t.Fatal("manual group was replaced")
	}
}
