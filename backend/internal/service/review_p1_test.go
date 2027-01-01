// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
	"go.uber.org/zap"
)

// The target serves v1 and the source serves v2. A new revision is
// frozen after approval and another before rollback. Neither belongs
// to the operation under review.
func TestReviewP1PromotionRevisions(t *testing.T) {
	f := newAdhesionFixture(t, true)
	src := testdb.Env(t, f.pool, "source")
	f.must(f.plans.AcceptOfflineWindow(f.ctx, f.admin, src, 15*time.Minute))
	api := f.api("[]")
	gold := f.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	freeze := func(n int) {
		t.Helper()
		p, err := f.plans.GetPlan(f.ctx, gold.ID)
		f.must(err)
		rules := fmt.Sprintf(`{"flows":[{"id":"quota","request":[{"id":"q1","name":"limit-count","config":{"count":%d,"time_window":60}}]}]}`, n*100)
		p, err = f.plans.UpdateDraft(f.ctx, gold.ID, p.Version, []byte(rules))
		f.must(err)
		rev, created, err := f.plans.FreezeRevision(f.ctx, f.admin, gold.ID, p.Version)
		f.must(err)
		if !created || rev.Revision != n {
			t.Fatalf("expected revision %d", n)
		}
	}
	_, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin)
	f.must(err)
	freeze(2)
	_, err = f.svc.Adhere(f.ctx, api.ID, src, &f.admin)
	f.must(err)
	from := *f
	from.env = src
	if from.served(api.ID)[gold.ID] != 2 || f.served(api.ID)[gold.ID] != 1 {
		t.Fatal("wrong initial deployments")
	}
	promos := NewPromotionService(repository.NewPromotionRequestRepository(f.pool), f.deps, f.defs, f.svc, zap.NewNop())
	request, err := promos.Create(f.ctx, &model.CreatePromotionRequest{ApiDefinitionID: api.ID, SourceEnvID: src, TargetEnvID: f.env}, f.admin)
	f.must(err)
	_, err = promos.Review(f.ctx, request.ID, "approve", f.admin, "reviewed")
	f.must(err)
	freeze(3)
	// The edited filter is absent in both the promoted and the previous snapshot.
	_, err = f.plans.PutAPISettings(f.ctx, f.admin, model.APIPlanSettings{
		APIDefinitionID: api.ID, KeyHeader: "apikey",
		Filter: []byte(`{"mode":"deny","rules":[{"id":"internal","paths":["/orders/internal/*"]}]}`),
	})
	f.must(err)
	checkSettings := func(phase string) {
		t.Helper()
		if f.scalar(`SELECT count(*) FROM api_deployments WHERE api_definition_id=$1 AND environment_id=$2
			AND plan_settings_snapshot->'filter' = 'null'::jsonb`, api.ID, f.env) != 1 {
			t.Errorf("%s used the new API filter absent from both snapshots", phase)
		}
	}
	_, err = promos.Execute(f.ctx, request.ID, f.admin)
	f.must(err)
	checkSettings("promotion")
	if got := f.served(api.ID)[gold.ID]; got != 2 {
		t.Errorf("promotion deployed gold v%d, approved v2", got)
	}
	t.Logf("promotion revision rows after execution: %d", f.scalar("SELECT COUNT(*) FROM promotion_plan_revisions WHERE promotion_request_id=$1", request.ID))
	freeze(4)
	_, err = promos.Rollback(f.ctx, request.ID, f.admin)
	f.must(err)
	checkSettings("rollback")
	if got := f.served(api.ID)[gold.ID]; got != 1 {
		t.Errorf("rollback deployed gold v%d, previous target was v1", got)
	}
	if got := from.served(api.ID)[gold.ID]; got != 2 {
		t.Errorf("source changed to v%d", got)
	}
}
