// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

func TestReviewPlanIssueWhileOwnerIsInactive(t *testing.T) {
	f := newPlanSvcFixture(t)
	var owner uuid.UUID
	f.must(f.pool.QueryRow(f.ctx, `INSERT INTO users(username,display_name,role_id)
      SELECT 'owner','Owner',id FROM roles WHERE name='viewer' RETURNING id`).Scan(&owner))
	a, err := f.svc.CreateApplication(f.ctx, f.admin, ApplicationInput{Slug: "app", Name: "app", Owner: owner})
	f.must(err)
	s := f.accepted(f.plan("pro", "api_key", "auto", true), a, f.hml)
	_, err = f.pool.Exec(f.ctx, "UPDATE users SET is_active=false WHERE id=$1", owner)
	f.must(err)
	issued, err := f.svc.IssueKey(f.ctx, f.admin, s.ID, s.Version, PlanKeyOptions{})
	var state *repository.PlanStateError
	if issued != nil || !errors.As(err, &state) {
		t.Error("an inactive owner's subscription accepted a new key")
	}
	_, err = f.pool.Exec(f.ctx, "UPDATE users SET is_active=true WHERE id=$1", owner)
	f.must(err)
	keys, err := f.svc.ListKeys(f.ctx, s.ID)
	f.must(err)
	if len(keys) != 0 {
		t.Fatal("unexpected key after reactivation")
	}
	_, err = f.svc.IssueKey(f.ctx, f.admin, s.ID, s.Version, PlanKeyOptions{})
	f.must(err)
}

func TestReviewPlanNoopWritesPreserveVersion(t *testing.T) {
	f := newPlanSvcFixture(t)
	p := f.plan("pro", "api_key", "manual", true)
	draft, err := f.svc.UpdateDraft(f.ctx, p.ID, p.Version, p.Draft)
	f.must(err)
	if draft.Version != p.Version {
		t.Error("identical draft changed version")
	}
	offer, err := f.svc.UpdateOffer(f.ctx, p.ID, draft.Version, repository.PlanOffer{Name: p.Name, Validation: p.Validation})
	f.must(err)
	if offer.Version != draft.Version || offer.OfferVersion != draft.OfferVersion {
		t.Error("identical offer changed version")
	}
	app := f.app("app")
	a, err := f.svc.UpdateApplication(f.ctx, app.ID, app.Version, app.Name, app.Description)
	f.must(err)
	if a.Version != app.Version {
		t.Error("identical application changed version")
	}
	settings, err := f.svc.PutAPISettings(f.ctx, f.admin, model.APIPlanSettings{APIDefinitionID: f.api, KeyHeader: "apikey"})
	f.must(err)
	same, err := f.svc.PutAPISettings(f.ctx, f.admin, *settings)
	f.must(err)
	if same.Version != settings.Version {
		t.Error("identical settings changed version")
	}
	if _, err = f.svc.UpdateDraft(f.ctx, p.ID, p.Version-1, p.Draft); !errors.Is(err, repository.ErrPlanVersion) {
		t.Fatal("identical stale request must still fail")
	}
}

func TestReviewPlanClosedOfferAndDecisions(t *testing.T) {
	f := newPlanSvcFixture(t)
	p := f.plan("pro", "api_key", "manual", true)
	s, err := f.svc.RequestSubscription(f.ctx, f.admin, SubscriptionRequest{Plan: p.ID, Application: f.app("app").ID, Environment: f.hml})
	f.must(err)
	s, err = f.svc.DecideSubscription(f.ctx, f.admin, s.ID, s.Version, SubscriptionReject)
	f.must(err)
	_, err = f.svc.DecideSubscription(f.ctx, f.admin, s.ID, s.Version, SubscriptionReject)
	if err == nil {
		t.Error("rejected subscription was decided twice")
	}
	p, err = f.svc.SetPlanStatus(f.ctx, p.ID, p.Version, PlanActionClose)
	f.must(err)
	if _, err := f.svc.UpdateOffer(f.ctx, p.ID, p.Version, repository.PlanOffer{Name: "changed", Validation: "auto"}); err == nil {
		t.Error("edited a closed plan")
	}
}

func TestReviewPlanOfflineWindowMustBeUsable(t *testing.T) {
	f := newPlanSvcFixture(t)
	for _, w := range []time.Duration{60 * time.Second, 90 * time.Second, 180 * time.Second} {
		if err := f.svc.AcceptOfflineWindow(f.ctx, f.admin, f.hml, w); err == nil {
			t.Errorf("window %v gives no renewal margin at maximum skew", w)
		}
	}
	if err := f.svc.AcceptOfflineWindow(f.ctx, uuid.Nil, f.hml, PlanOfflineWindowDefault); err == nil {
		t.Error("accepted without operator")
	}
	f.must(f.svc.AcceptOfflineWindow(f.ctx, f.admin, f.hml, PlanOfflineWindowDefault))
	prev := f.desired(f.hml)
	f.must(f.svc.AcceptOfflineWindow(f.ctx, f.admin, f.hml, 5*time.Minute))
	if f.desired(f.hml) <= prev || f.desired(f.prd) != 0 {
		t.Fatal("changing the admission window did not invalidate the old generation")
	}
}

func TestReviewPlanAmbiguousRulesAndPolicyInputs(t *testing.T) {
	for name, raw := range map[string]string{
		"null":            "null",
		"duplicate":       `{"filter":{"mode":"allow","rules":[{"id":"r","paths":["/ok"]}]},"filter":null}`,
		"caseAlias":       `{"filter":{"mode":"allow","rules":[{"id":"r","paths":["/ok"]}]},"Filter":null}`,
		"emptySegment":    `{"flows":[{"id":"f","paths":["/orders//"]}]}`,
		"invalidCount":    `{"flows":[{"id":"f","request":[{"id":"p","name":"limit-count","config":{"count":3}}]}]}`,
		"counterRules":    `{"flows":[{"id":"f","request":[{"id":"p","name":"limit-count","config":{"rules":[{"count":1,"time_window":10,"key":"$remote_addr"}]}}]}]}`,
		"rate":            `{"flows":[{"id":"f","request":[{"id":"p","name":"limit-req","config":{"rate":0,"burst":1}}]}]}`,
		"ip":              `{"flows":[{"id":"f","request":[{"id":"p","name":"ip-restriction","config":{}}]}]}`,
		"duplicateConfig": `{"flows":[{"id":"f","request":[{"id":"p","name":"limit-count","config":{"count":4,"count":5,"time_window":10}}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := ParsePlanRules([]byte(raw)); err == nil {
				t.Error("accepted invalid plan")
			}
		})
	}
	if _, _, err := ParsePlanRules([]byte(`{"flows":[{"id":"f","name":"` + strings.Repeat("ç", 255) + `"}]}`)); err != nil {
		t.Errorf("valid Unicode: %v", err)
	}
}

// A13. Stop exactly where the first resource is removed. A publication
// cannot pass the open-plan check after cleanup already started.
func TestReviewPlanCannotOpenDuringAPIDeletion(t *testing.T) {
	f := newPlanSvcFixture(t)
	p := f.plan("pro", "api_key", "manual", false)
	_, _, err := f.svc.FreezeRevision(f.ctx, f.admin, p.ID, p.Version)
	f.must(err)
	p, err = f.svc.GetPlan(f.ctx, p.ID)
	f.must(err)
	_, err = f.pool.Exec(f.ctx, "INSERT INTO api_deployments(api_definition_id,environment_id,service_id) VALUES($1,$2,'test-service')", f.api, f.hml)
	f.must(err)
	conflict := make(chan error, 1)
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			_, err := f.svc.SetPlanStatus(r.Context(), p.ID, p.Version, PlanActionPublish)
			select {
			case conflict <- err:
			default:
			}
		}
		_, _ = w.Write([]byte(`{"deleted":"1"}`))
	}))
	defer admin.Close()
	registry := adminAPIs(NewAPISIXClientRegistry(repository.NewEnvironmentRepository(f.pool), zap.NewNop()), admin.URL)
	apis := NewApiDefinitionService(repository.NewApiDefinitionRepository(f.pool), repository.NewApiDeploymentRepository(f.pool), registry, nil, zap.NewNop())
	err = apis.Delete(f.ctx, f.api)
	select {
	case e := <-conflict:
		var state *repository.PlanStateError
		if !errors.As(e, &state) || state.Constraint != "plans_api_deleting" {
			t.Errorf("concurrent publication: %v", e)
		}
	default:
		t.Fatal("expected removal of the service")
	}
	if err != nil {
		t.Fatalf("refused after cleanup: %v", err)
	}
}

// A guard must not hold the final connection required for cleanup.
func TestReviewPlanAPIDeletionWithOnePoolSlot(t *testing.T) {
	f := newPlanSvcFixture(t)
	cfg := f.pool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(f.ctx, cfg)
	f.must(err)
	defer pool.Close()
	apis := NewApiDefinitionService(repository.NewApiDefinitionRepository(pool), repository.NewApiDeploymentRepository(pool), nil, nil, zap.NewNop())
	ctx, cancel := context.WithTimeout(f.ctx, 3*time.Second)
	defer cancel()
	f.must(apis.Delete(ctx, f.api))
}
