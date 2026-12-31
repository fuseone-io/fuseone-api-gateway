// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

type planSvcFixture struct {
	t     *testing.T
	ctx   context.Context
	pool  *pgxpool.Pool
	svc   *PlanService
	admin uuid.UUID
	api   uuid.UUID
	hml   uuid.UUID
	prd   uuid.UUID
	clock time.Time
}

func newPlanSvcFixture(t *testing.T) *planSvcFixture {
	t.Helper()
	pool, _ := testdb.Pool(t)
	f := &planSvcFixture{t: t, ctx: context.Background(), pool: pool,
		svc: NewPlanService(repository.NewPlanRepository(pool)), clock: time.Now().UTC().Truncate(time.Second)}
	f.svc.now = func() time.Time { return f.clock }
	if err := pool.QueryRow(f.ctx, `SELECT id FROM users WHERE username = 'admin'`).Scan(&f.admin); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(f.ctx, `INSERT INTO api_definitions (name, definition) VALUES ('orders', '{}') RETURNING id`).Scan(&f.api); err != nil {
		t.Fatal(err)
	}
	f.hml = testdb.Env(t, pool, "hml")
	f.prd = testdb.Env(t, pool, "prd")
	return f
}

func (f *planSvcFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *planSvcFixture) plan(slug, security, validation string, published bool) *model.Plan {
	f.t.Helper()
	p, err := f.svc.CreatePlan(f.ctx, f.admin, f.api, PlanInput{Slug: slug, Security: security, Validation: validation,
		Name: strings.ToUpper(slug), Draft: []byte(`{"filter":{"mode":"allow","rules":[{"id":"get-orders","methods":["GET"],"paths":["/orders/*"]}]}}`)})
	f.must(err)
	if !published {
		return p
	}
	_, _, err = f.svc.FreezeRevision(f.ctx, f.admin, p.ID, p.Version)
	f.must(err)
	p, err = f.svc.GetPlan(f.ctx, p.ID)
	f.must(err)
	p, err = f.svc.SetPlanStatus(f.ctx, p.ID, p.Version, PlanActionPublish)
	f.must(err)
	return p
}

func (f *planSvcFixture) app(slug string) *model.Application {
	f.t.Helper()
	a, err := f.svc.CreateApplication(f.ctx, f.admin, ApplicationInput{Slug: slug, Name: slug, Owner: f.admin})
	f.must(err)
	return a
}

func (f *planSvcFixture) accepted(p *model.Plan, a *model.Application, env uuid.UUID) *model.PlanSubscription {
	f.t.Helper()
	s, err := f.svc.RequestSubscription(f.ctx, f.admin, SubscriptionRequest{Plan: p.ID, Application: a.ID, Environment: env})
	f.must(err)
	if s.Status == model.PlanSubscriptionPending {
		s, err = f.svc.DecideSubscription(f.ctx, f.admin, s.ID, s.Version, SubscriptionApprove)
		f.must(err)
	}
	return s
}

func (f *planSvcFixture) desired(env uuid.UUID) int64 {
	d, _, err := f.svc.repo.AccessGeneration(f.ctx, env)
	f.must(err)
	return d
}

// [A01] Editing the offer changes no rule: no revision, no access generation.
func TestEditingTheOfferLeavesTheRulesAlone(t *testing.T) {
	f := newPlanSvcFixture(t)
	p := f.plan("pro", model.PlanSecurityAPIKey, "auto", true)
	f.accepted(p, f.app("app-a"), f.hml)
	gen := f.desired(f.hml)

	q, err := f.svc.UpdateOffer(f.ctx, p.ID, p.Version, repository.PlanOffer{Name: "Pro (new name)",
		Description: "Fifty calls a second", Characteristics: []string{"SLA 99.9"}, Validation: "auto"})
	f.must(err)
	if q.Version == p.Version || q.OfferVersion != p.OfferVersion+1 {
		t.Fatalf("versions %d/%d after %d/%d", q.Version, q.OfferVersion, p.Version, p.OfferVersion)
	}
	if *q.LatestRevision != *p.LatestRevision || string(q.Draft) != string(p.Draft) {
		t.Fatal("the offer edit touched the rules")
	}
	if f.desired(f.hml) != gen {
		t.Fatal("the offer edit advanced the access generation")
	}
}

// [A10] Freezing an unchanged draft makes no revision and no new version;
// a stale ETag is refused, also after the plan was closed.
func TestRevisionsAndETags(t *testing.T) {
	f := newPlanSvcFixture(t)
	p := f.plan("pro", model.PlanSecurityAPIKey, "manual", true)
	rev, created, err := f.svc.FreezeRevision(f.ctx, f.admin, p.ID, p.Version)
	f.must(err)
	if created || rev.Revision != 1 {
		t.Fatalf("revision %d, created %v", rev.Revision, created)
	}
	again, err := f.svc.GetPlan(f.ctx, p.ID)
	f.must(err)
	if again.Version != p.Version {
		t.Fatal("an unchanged freeze changed the version")
	}

	stale := p.Version
	p, err = f.svc.UpdateDraft(f.ctx, p.ID, p.Version, []byte(`{"flows":[{"id":"quota","request":[
		{"id":"q1","name":"limit-count","config":{"count":100,"time_window":60}}]}]}`))
	f.must(err)
	if _, err := f.svc.UpdateDraft(f.ctx, p.ID, stale, []byte(`{}`)); !errors.Is(err, repository.ErrPlanVersion) {
		t.Fatalf("stale ETag: %v", err)
	}
	rev, created, err = f.svc.FreezeRevision(f.ctx, f.admin, p.ID, p.Version)
	f.must(err)
	if !created || rev.Revision != 2 {
		t.Fatalf("revision %d, created %v", rev.Revision, created)
	}
	p, err = f.svc.GetPlan(f.ctx, p.ID)
	f.must(err)
	open := p.Version
	_, err = f.svc.SetPlanStatus(f.ctx, p.ID, p.Version, PlanActionClose)
	f.must(err)
	if _, err := f.svc.SetPlanStatus(f.ctx, p.ID, open, PlanActionPublish); !errors.Is(err, repository.ErrPlanVersion) {
		t.Fatalf("an ETag from before closing: %v", err)
	}
	cur, _ := f.svc.GetPlan(f.ctx, p.ID)
	var state *repository.PlanStateError
	if _, err := f.svc.UpdateDraft(f.ctx, p.ID, cur.Version, []byte(`{}`)); !errors.As(err, &state) {
		t.Fatalf("editing a closed plan: %v", err)
	}
}

// [A11] A subscription names its environment: without one nothing is
// written; one environment's subscription grants nothing in another.
func TestASubscriptionNeedsItsEnvironment(t *testing.T) {
	f := newPlanSvcFixture(t)
	p := f.plan("pro", model.PlanSecurityAPIKey, "auto", true)
	a := f.app("app-a")
	var inv *PlanInvalidError
	if _, err := f.svc.RequestSubscription(f.ctx, f.admin, SubscriptionRequest{Plan: p.ID, Application: a.ID}); !errors.As(err, &inv) {
		t.Fatalf("no environment: %v", err)
	}
	var n int
	f.must(f.pool.QueryRow(f.ctx, `SELECT COUNT(*) FROM plan_subscriptions`).Scan(&n))
	if n != 0 {
		t.Fatalf("%d subscriptions written", n)
	}
	s := f.accepted(p, a, f.hml)
	if s.EnvironmentID != f.hml || s.Status != model.PlanSubscriptionAccepted {
		t.Fatalf("subscription %+v", s)
	}
	f.must(f.pool.QueryRow(f.ctx, `SELECT COUNT(*) FROM plan_subscriptions WHERE environment_id = $1`, f.prd).Scan(&n))
	if n != 0 {
		t.Fatal("access reached another environment")
	}
	// A manual plan waits for a decision.
	q := f.plan("gold", model.PlanSecurityAPIKey, "manual", true)
	w, err := f.svc.RequestSubscription(f.ctx, f.admin, SubscriptionRequest{Plan: q.ID, Application: a.ID, Environment: f.prd})
	f.must(err)
	if w.Status != model.PlanSubscriptionPending {
		t.Fatalf("manual plan: %s", w.Status)
	}
	var conflict *repository.PlanConflictError
	if _, err := f.svc.RequestSubscription(f.ctx, f.admin, SubscriptionRequest{Plan: q.ID, Application: a.ID, Environment: f.hml}); !errors.As(err, &conflict) {
		t.Fatalf("second open subscription in hml: %v", err)
	}
}

var tokenFormat = regexp.MustCompile(`^fo_pk_[A-Za-z0-9_-]{43}$`)

// [A10, A19] A key is shown once: the token is never stored nor read back,
// a repeated request issues nothing, and a second key is a rotation asked for.
func TestAKeyIsShownOnce(t *testing.T) {
	f := newPlanSvcFixture(t)
	s := f.accepted(f.plan("pro", model.PlanSecurityAPIKey, "auto", true), f.app("app-a"), f.hml)
	k, err := f.svc.IssueKey(f.ctx, f.admin, s.ID, s.Version, PlanKeyOptions{})
	f.must(err)
	if !tokenFormat.MatchString(k.Token) || k.Key.Hint != k.Token[len(k.Token)-4:] {
		t.Fatalf("token %q hint %q", k.Token, k.Key.Hint)
	}
	var stored string
	f.must(f.pool.QueryRow(f.ctx, `SELECT to_jsonb(k)::text FROM plan_keys k WHERE id = $1`, k.Key.ID).Scan(&stored))
	if strings.Contains(stored, k.Token) || strings.Contains(stored, k.Token[6:30]) {
		t.Fatal("the token is stored")
	}
	if !strings.Contains(stored, PlanKeyVerifier(k.Token)) {
		t.Fatal("the verifier is not the SHA-256 of the token")
	}
	if _, err := f.svc.IssueKey(f.ctx, f.admin, s.ID, s.Version, PlanKeyOptions{}); !errors.Is(err, repository.ErrPlanVersion) {
		t.Fatalf("a repeated request: %v", err)
	}
	if _, err := f.svc.IssueKey(f.ctx, f.admin, s.ID, k.SubscriptionVersion, PlanKeyOptions{}); !errors.Is(err, ErrPlanKeyExists) {
		t.Fatalf("a second key without rotation: %v", err)
	}
	keys, err := f.svc.ListKeys(f.ctx, s.ID)
	f.must(err)
	var buf bytes.Buffer
	for _, k := range keys {
		buf.WriteString(k.Hint + k.ID.String())
	}
	if len(keys) != 1 || strings.Contains(buf.String(), "sha256") {
		t.Fatalf("listed %d keys", len(keys))
	}
}

// [A12] A rotation's grace never grows: a second rotation does not lengthen
// the first key's; revoking ends a key in grace at once.
func TestARotationNeverLengthensAGrace(t *testing.T) {
	f := newPlanSvcFixture(t)
	s := f.accepted(f.plan("pro", model.PlanSecurityAPIKey, "auto", true), f.app("app-a"), f.hml)
	k1, err := f.svc.IssueKey(f.ctx, f.admin, s.ID, s.Version, PlanKeyOptions{})
	f.must(err)
	k2, err := f.svc.IssueKey(f.ctx, f.admin, s.ID, k1.SubscriptionVersion, PlanKeyOptions{Rotate: true})
	f.must(err)
	week := 7 * 24 * time.Hour
	k3, err := f.svc.IssueKey(f.ctx, f.admin, s.ID, k2.SubscriptionVersion, PlanKeyOptions{Rotate: true, Grace: &week})
	f.must(err)
	ends := map[uuid.UUID]*time.Time{}
	keys, err := f.svc.ListKeys(f.ctx, s.ID)
	f.must(err)
	for _, k := range keys {
		ends[k.ID] = k.GraceUntil
	}
	if g := ends[k1.Key.ID]; g == nil || !g.Equal(f.clock.Add(PlanKeyDefaultGrace)) {
		t.Fatalf("first key's grace %v, want %v", g, f.clock.Add(PlanKeyDefaultGrace))
	}
	if g := ends[k2.Key.ID]; g == nil || !g.Equal(f.clock.Add(week)) {
		t.Fatalf("second key's grace %v", g)
	}
	if ends[k3.Key.ID] != nil {
		t.Fatal("the new key has a grace")
	}
	over := week + time.Second
	var inv *PlanInvalidError
	if _, err := f.svc.IssueKey(f.ctx, f.admin, s.ID, k3.SubscriptionVersion, PlanKeyOptions{Rotate: true, Grace: &over}); !errors.As(err, &inv) {
		t.Fatalf("a grace over 7 days: %v", err)
	}
	r, err := f.svc.RevokeKey(f.ctx, f.admin, k2.Key.ID, "incident")
	f.must(err)
	if r.RevokedAt == nil || *r.RevokedReason != "incident" {
		t.Fatalf("revoked %+v", r)
	}
	if _, err := f.svc.RevokeKey(f.ctx, f.admin, k2.Key.ID, "again"); err != nil {
		t.Fatalf("revoking again: %v", err)
	}
	after, _ := f.svc.repo.GetKey(f.ctx, f.svc.repo.Pool(), k2.Key.ID)
	if *after.RevokedReason != "incident" {
		t.Fatal("a second revocation rewrote the first")
	}
}

// [A10] Two requests with the same ETag issue one key.
func TestConcurrentIssuesMakeOneKey(t *testing.T) {
	f := newPlanSvcFixture(t)
	s := f.accepted(f.plan("pro", model.PlanSecurityAPIKey, "auto", true), f.app("app-a"), f.hml)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = f.svc.IssueKey(f.ctx, f.admin, s.ID, s.Version, PlanKeyOptions{})
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, repository.ErrPlanVersion):
			t.Fatalf("unexpected: %v", err)
		}
	}
	keys, _ := f.svc.ListKeys(f.ctx, s.ID)
	if ok != 1 || len(keys) != 1 {
		t.Fatalf("%d issued, %d keys", ok, len(keys))
	}
}

// [A13] Closing a plan while its subscriptions are approved and issued
// leaves no access: whatever the order, no accepted subscription and no live
// key remain on the closed plan.
func TestClosingRacesLeaveNoAccess(t *testing.T) {
	for round := 0; round < 5; round++ {
		f := newPlanSvcFixture(t)
		p := f.plan("pro", model.PlanSecurityAPIKey, "manual", true)
		var pending []*model.PlanSubscription
		for i := 0; i < 4; i++ {
			env := f.hml
			if i%2 == 1 {
				env = f.prd
			}
			s, err := f.svc.RequestSubscription(f.ctx, f.admin, SubscriptionRequest{Plan: p.ID,
				Application: f.app("app-" + string(rune('a'+i))).ID, Environment: env})
			f.must(err)
			pending = append(pending, s)
		}
		var wg sync.WaitGroup
		for _, s := range pending {
			wg.Add(1)
			go func(s *model.PlanSubscription) {
				defer wg.Done()
				a, err := f.svc.DecideSubscription(f.ctx, f.admin, s.ID, s.Version, SubscriptionApprove)
				if err == nil {
					_, _ = f.svc.IssueKey(f.ctx, f.admin, a.ID, a.Version, PlanKeyOptions{})
				}
			}(s)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.svc.SetPlanStatus(f.ctx, p.ID, p.Version, PlanActionClose)
			f.must(err)
		}()
		wg.Wait()
		var open, live int
		f.must(f.pool.QueryRow(f.ctx, `SELECT
			(SELECT COUNT(*) FROM plan_subscriptions WHERE plan_id = $1 AND status IN ('pending','accepted','paused')),
			(SELECT COUNT(*) FROM plan_keys k JOIN plan_subscriptions s ON s.id = k.subscription_id
				WHERE s.plan_id = $1 AND k.revoked_at IS NULL)`, p.ID).Scan(&open, &live))
		if open != 0 || live != 0 {
			t.Fatalf("round %d: %d open subscriptions, %d live keys on a closed plan", round, open, live)
		}
	}
}

// Deciding goes through the states it may: resume is from paused only.
func TestSubscriptionDecisions(t *testing.T) {
	f := newPlanSvcFixture(t)
	p := f.plan("pro", model.PlanSecurityAPIKey, "manual", true)
	s, err := f.svc.RequestSubscription(f.ctx, f.admin, SubscriptionRequest{Plan: p.ID, Application: f.app("app-a").ID, Environment: f.hml})
	f.must(err)
	var state *repository.PlanStateError
	if _, err := f.svc.DecideSubscription(f.ctx, f.admin, s.ID, s.Version, SubscriptionResume); !errors.As(err, &state) {
		t.Fatalf("resume a pending one: %v", err)
	}
	s, err = f.svc.DecideSubscription(f.ctx, f.admin, s.ID, s.Version, SubscriptionApprove)
	f.must(err)
	if s.DecidedAt == nil {
		t.Fatal("no decision time")
	}
	s, err = f.svc.DecideSubscription(f.ctx, f.admin, s.ID, s.Version, SubscriptionPause)
	f.must(err)
	s, err = f.svc.DecideSubscription(f.ctx, f.admin, s.ID, s.Version, SubscriptionResume)
	f.must(err)
	s, err = f.svc.DecideSubscription(f.ctx, f.admin, s.ID, s.Version, SubscriptionClose)
	f.must(err)
	if s.Status != model.PlanSubscriptionClosed || *s.CloseReason != "closed_by_operator" {
		t.Fatalf("closed: %s %v", s.Status, s.CloseReason)
	}
	if _, err := f.svc.DecideSubscription(f.ctx, f.admin, s.ID, s.Version, SubscriptionResume); !errors.As(err, &state) {
		t.Fatalf("resume a closed one: %v", err)
	}
}

// API settings: apikey alone for now, a valid filter, and their own ETag.
func TestAPIPlanSettings(t *testing.T) {
	f := newPlanSvcFixture(t)
	var inv *PlanInvalidError
	if _, err := f.svc.PutAPISettings(f.ctx, f.admin, model.APIPlanSettings{APIDefinitionID: f.api, KeyHeader: "authorization"}); !errors.As(err, &inv) {
		t.Fatalf("authorization: %v", err)
	}
	s, err := f.svc.PutAPISettings(f.ctx, f.admin, model.APIPlanSettings{APIDefinitionID: f.api, KeyHeader: "apikey",
		Filter: []byte(`{"mode":"deny","rules":[{"id":"internal","paths":["/orders/internal/*"]}]}`)})
	f.must(err)
	if s.UpstreamAuthorization != "reserved" || s.Version != 1 {
		t.Fatalf("settings %+v", s)
	}
	if _, err := f.svc.PutAPISettings(f.ctx, f.admin, model.APIPlanSettings{APIDefinitionID: f.api, KeyHeader: "apikey"}); !errors.Is(err, repository.ErrPlanVersion) {
		t.Fatalf("creating twice: %v", err)
	}
	s.UpstreamAuthorization = "passthrough"
	s, err = f.svc.PutAPISettings(f.ctx, f.admin, *s)
	f.must(err)
	if s.Version != 2 || s.UpstreamAuthorization != "passthrough" {
		t.Fatalf("settings %+v", s)
	}
}

// The offline window is accepted per environment, within its bounds.
func TestAcceptingTheOfflineWindow(t *testing.T) {
	f := newPlanSvcFixture(t)
	var inv *PlanInvalidError
	for _, w := range []time.Duration{0, 59 * time.Second, 25 * time.Hour, 90*time.Second + time.Millisecond} {
		if err := f.svc.AcceptOfflineWindow(f.ctx, f.admin, f.hml, w); !errors.As(err, &inv) {
			t.Fatalf("window %v: %v", w, err)
		}
	}
	f.must(f.svc.AcceptOfflineWindow(f.ctx, f.admin, f.hml, PlanOfflineWindowDefault))
	var secs int
	var by uuid.UUID
	f.must(f.pool.QueryRow(f.ctx, `SELECT plans_offline_window_seconds, plans_window_accepted_by FROM environments WHERE id = $1`, f.hml).Scan(&secs, &by))
	if secs != 900 || by != f.admin {
		t.Fatalf("window %d by %s", secs, by)
	}
	if err := f.svc.AcceptOfflineWindow(f.ctx, f.admin, uuid.New(), PlanOfflineWindowDefault); !errors.Is(err, repository.ErrPlanNotFound) {
		t.Fatalf("unknown environment: %v", err)
	}
}

// An API with an open plan is not deleted, and its deployments stay: the
// check comes before anything is removed from the gateway. Closed, it goes.
func TestDeletingAnAPIWithAnOpenPlanRemovesNothing(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	admin := permissiveAdmin(t)
	registry := adminAPIs(NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop()), admin.URL)
	defs := repository.NewApiDefinitionRepository(pool)
	deployments := repository.NewApiDeploymentRepository(pool)
	apis := NewApiDefinitionService(defs, deployments, registry, nil, zap.NewNop())
	plans := NewPlanService(repository.NewPlanRepository(pool))
	def := &model.ApiDefinition{Name: "orders", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"orders","context_path":"/orders","endpoint":{"nodes":{"backend:80":1}},
			"flows":[{"id":"f1","name":"list","entrypoint":{"path":"/list","methods":["GET"]},"policies":[]}]}`)}
	if err := defs.Create(ctx, def); err != nil {
		t.Fatal(err)
	}
	if _, err := apis.Deploy(ctx, def.ID, uuid.Nil, nil); err != nil {
		t.Fatal(err)
	}
	var actor uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE username = 'admin'`).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	p, err := plans.CreatePlan(ctx, actor, def.ID, PlanInput{Slug: "free", Security: model.PlanSecurityKeyless, Name: "Free"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plans.FreezeRevision(ctx, actor, p.ID, p.Version); err != nil {
		t.Fatal(err)
	}
	p, _ = plans.GetPlan(ctx, p.ID)
	if p, err = plans.SetPlanStatus(ctx, p.ID, p.Version, PlanActionPublish); err != nil {
		t.Fatal(err)
	}

	if err := apis.Delete(ctx, def.ID); !errors.Is(err, ErrApiHasOpenPlans) {
		t.Fatalf("delete with an open plan: %v", err)
	}
	if list, _ := deployments.ListByAPI(ctx, def.ID); len(list) != 1 {
		t.Fatalf("%d deployments left after the refusal", len(list))
	}
	if _, err := plans.SetPlanStatus(ctx, p.ID, p.Version, PlanActionClose); err != nil {
		t.Fatal(err)
	}
	if err := apis.Delete(ctx, def.ID); err != nil {
		t.Fatalf("delete once closed: %v", err)
	}
}
