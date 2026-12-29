// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// portalSetup: the environments staging and prod (and the default one),
// each on its gateway store, with the plans gold and silver; an API
// published to staging and prod, offering gold on the portal; two
// developers and an operator.
type portalSetup struct {
	t                  *testing.T
	pool               *pgxpool.Pool
	subs               *repository.SubscriptionRepository
	deploys            *repository.ApiDeploymentRepository
	store              *repository.GatewayConfigRepository
	def, staging, prod uuid.UUID
	envs               []uuid.UUID
	clients            adminClients
	svc                *SubscriptionService
	api                uuid.UUID
	ana, bruno, admin  uuid.UUID
	logs               *observer.ObservedLogs
	poolExec           func(sql string, args ...any)
}

func newPortalSetup(t *testing.T) *portalSetup {
	t.Helper()
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	s := &portalSetup{t: t, pool: pool, subs: repository.NewSubscriptionRepository(pool),
		deploys: repository.NewApiDeploymentRepository(pool), store: repository.NewGatewayConfigRepository(pool)}
	s.poolExec = func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	s.staging = testdb.Env(t, pool, "portal-staging")
	s.prod = testdb.Env(t, pool, "portal-prod")
	if err := pool.QueryRow(ctx, `SELECT id FROM environments WHERE is_default`).Scan(&s.def); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `SELECT id FROM environments`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var env uuid.UUID
		if err := rows.Scan(&env); err != nil {
			t.Fatal(err)
		}
		s.envs = append(s.envs, env)
	}
	rows.Close()
	s.clients = adminClients{}
	for _, env := range s.envs {
		s.clients[env] = NewStoreAdminClient(s.store, env, nil, zap.NewNop())
		for _, plan := range []string{"gold", "silver"} {
			if _, err := s.clients[env].Update(ctx, "consumer_groups", plan, json.RawMessage(`{"plugins":{}}`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	core, logs := observer.New(zap.DebugLevel)
	s.logs = logs
	s.svc = NewSubscriptionService(s.subs, s.deploys, repository.NewEnvironmentRepository(pool), s.clients, zap.New(core)).
		WithPortalKeys(NewCryptoService("portal-test-secret"))
	if err := pool.QueryRow(ctx, `INSERT INTO api_definitions (name, definition) VALUES ('orders', '{}') RETURNING id`).Scan(&s.api); err != nil {
		t.Fatal(err)
	}
	s.publish(s.api, s.staging, "svc-staging")
	s.publish(s.api, s.prod, "svc-prod")
	s.offer(s.api, "gold")
	s.ana = developer(t, pool, "ana")
	s.bruno = developer(t, pool, "bruno")
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE username = 'admin'`).Scan(&s.admin); err != nil {
		t.Fatal(err)
	}
	return s
}

func developer(t *testing.T, pool *pgxpool.Pool, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(), `INSERT INTO users (username, email, display_name, password_hash, role_id)
		SELECT $1::text, $1::text || '@example.com', $1::text, 'x', id FROM roles WHERE name = 'developer' RETURNING id`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (s *portalSetup) publish(api, env uuid.UUID, service string) {
	s.t.Helper()
	if _, err := s.deploys.Upsert(context.Background(), api, env, service, []string{"r"}, json.RawMessage(`{}`), nil); err != nil {
		s.t.Fatal(err)
	}
}

func (s *portalSetup) offer(api uuid.UUID, plans ...string) {
	s.t.Helper()
	if err := s.svc.SetOfferedPlans(context.Background(), api, plans); err != nil {
		s.t.Fatal(err)
	}
}

// consumer is the consumer name names in env, nil when there is none.
func (s *portalSetup) consumer(env uuid.UUID, name string) map[string]any {
	s.t.Helper()
	raw, found, err := s.store.Get(context.Background(), env, "consumers", name)
	if err != nil {
		s.t.Fatal(err)
	}
	if !found {
		return nil
	}
	var c map[string]any
	if err := json.Unmarshal(raw, &c); err != nil {
		s.t.Fatal(err)
	}
	return c
}

// holders are the consumers, in every environment, whose key-auth key is key.
func (s *portalSetup) holders(key string) []string {
	s.t.Helper()
	var out []string
	for _, env := range s.envs {
		all, _, err := s.store.ReadAll(context.Background(), env, []string{"consumers"})
		if err != nil {
			s.t.Fatal(err)
		}
		for _, e := range all["consumers"] {
			var c struct {
				Username string `json:"username"`
				Plugins  struct {
					KeyAuth struct {
						Key string `json:"key"`
					} `json:"key-auth"`
				} `json:"plugins"`
			}
			if err := json.Unmarshal(e.Value, &c); err != nil {
				s.t.Fatal(err)
			}
			if c.Plugins.KeyAuth.Key == key {
				out = append(out, env.String()+"/"+c.Username)
			}
		}
	}
	return out
}

func (s *portalSetup) subscribe(dev uuid.UUID, plan string) *model.Subscription {
	s.t.Helper()
	sub, err := s.svc.SubscribeFromPortal(context.Background(), s.api, plan, "", dev)
	if err != nil {
		s.t.Fatal(err)
	}
	return sub
}

func (s *portalSetup) approved(dev uuid.UUID) *model.Subscription {
	s.t.Helper()
	sub := s.subscribe(dev, "gold")
	if _, err := s.svc.Approve(context.Background(), sub.ID, s.admin); err != nil {
		s.t.Fatal(err)
	}
	return sub
}

func (s *portalSetup) issue(sub *model.Subscription, dev uuid.UUID) *IssuedKey {
	s.t.Helper()
	k, err := s.svc.IssueKey(context.Background(), sub.ID, dev)
	if err != nil {
		s.t.Fatal(err)
	}
	return k
}

func keyOf(c map[string]any) any {
	plugins, _ := c["plugins"].(map[string]any)
	auth, _ := plugins["key-auth"].(map[string]any)
	return auth["key"]
}

func labelOf(c map[string]any, name string) any {
	labels, _ := c["labels"].(map[string]any)
	return labels[name]
}

// A portal subscription's consumer is named by the subscription, carries
// its plan and the key its developer issued, and is bound to the API's
// service in each environment the API is published to: nowhere else.
func TestPortalKeyIsBoundToTheAPIInEachPublishedEnvironment(t *testing.T) {
	s := newPortalSetup(t)
	sub := s.approved(s.ana)
	if sub.ConsumerUsername != "dev-"+sub.ID.String() || sub.Origin != model.SubscriptionFromPortal {
		t.Fatalf("subscription: consumer %q, origin %q", sub.ConsumerUsername, sub.Origin)
	}
	for _, env := range s.envs {
		if c := s.consumer(env, sub.ConsumerUsername); c != nil {
			t.Fatalf("a consumer before any key was issued: %v", c)
		}
	}
	k := s.issue(sub, s.ana)
	if !strings.HasPrefix(k.Key, "fo_") || len(k.Key) < 40 || k.Pending != 0 {
		t.Fatalf("issued: %q, pending %d", k.Key, k.Pending)
	}
	for env, service := range map[uuid.UUID]string{s.staging: "svc-staging", s.prod: "svc-prod"} {
		c := s.consumer(env, sub.ConsumerUsername)
		if c == nil {
			t.Fatalf("no consumer in %s", env)
		}
		if keyOf(c) != k.Key || c["group_id"] != "gold" ||
			labelOf(c, "_fuseone_service") != service || labelOf(c, "_fuseone_subscription") != sub.ID.String() {
			t.Fatalf("consumer in %s: %v", env, c)
		}
	}
	if c := s.consumer(s.def, sub.ConsumerUsername); c != nil {
		t.Fatalf("a consumer in the default environment, where the API is not published: %v", c)
	}
}

// An API published nowhere gives its portal subscribers no consumer until
// it is published; its first deployment brings it.
func TestPortalConsumersFollowTheFirstDeployment(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	var api uuid.UUID
	if err := s.pool.QueryRow(ctx, `INSERT INTO api_definitions (name, definition) VALUES ('billing', '{}') RETURNING id`).Scan(&api); err != nil {
		t.Fatal(err)
	}
	s.offer(api, "gold")
	sub, err := s.svc.SubscribeFromPortal(ctx, api, "gold", "", s.ana)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.Approve(ctx, sub.ID, s.admin); err != nil {
		t.Fatal(err)
	}
	k := s.issue(sub, s.ana)
	if got := s.holders(k.Key); len(got) != 0 {
		t.Fatalf("consumers of an API published nowhere: %v", got)
	}
	s.publish(api, s.staging, "svc-billing")
	if err := s.svc.ProvisionAPI(ctx, api); err != nil {
		t.Fatal(err)
	}
	if c := s.consumer(s.staging, sub.ConsumerUsername); c == nil || labelOf(c, "_fuseone_service") != "svc-billing" {
		t.Fatalf("after the first deployment: %v", c)
	}
}

// A new key replaces the old one everywhere: the old one is accepted
// nowhere.
func TestRotatingThePortalKeyRetiresTheOldOne(t *testing.T) {
	s := newPortalSetup(t)
	sub := s.approved(s.ana)
	old := s.issue(sub, s.ana)
	next := s.issue(sub, s.ana)
	if next.Key == old.Key {
		t.Fatal("the same key twice")
	}
	if got := s.holders(old.Key); len(got) != 0 {
		t.Fatalf("the old key is still held by %v", got)
	}
	if got := s.holders(next.Key); len(got) != 2 {
		t.Fatalf("the new key is held by %v, want staging and prod", got)
	}
}

// Suspending takes the consumers away everywhere; reactivating brings
// them back with the same key; revoking takes them, and the key, away.
func TestSuspensionAndRevocationTakeThePortalConsumersAway(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.approved(s.ana)
	k := s.issue(sub, s.ana)
	if _, err := s.svc.Suspend(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if got := s.holders(k.Key); len(got) != 0 {
		t.Fatalf("suspended, the key is held by %v", got)
	}
	if _, err := s.svc.IssueKey(ctx, sub.ID, s.ana); !errors.Is(err, ErrSubscriptionNotActive) {
		t.Fatalf("a key for a suspended subscription: %v", err)
	}
	if _, err := s.svc.Reactivate(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if got := s.holders(k.Key); len(got) != 2 {
		t.Fatalf("reactivated, the key is held by %v", got)
	}
	if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := s.holders(k.Key); len(got) != 0 {
		t.Fatalf("revoked, the key is held by %v", got)
	}
	cred, err := s.subs.PortalCredential(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cred == nil || cred.KeySealed != "" {
		t.Fatalf("revoked, the sealed key is kept: %+v", cred)
	}
	if _, err := s.svc.IssueKey(ctx, sub.ID, s.ana); !errors.Is(err, ErrSubscriptionNotActive) {
		t.Fatalf("a key for a revoked subscription: %v", err)
	}
}

// A developer issues keys for their own active portal subscriptions only.
func TestOnlyTheOwnerIssuesKeysForActiveSubscriptions(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	mine := s.approved(s.ana)
	if _, err := s.svc.IssueKey(ctx, mine.ID, s.bruno); !errors.Is(err, ErrSubscriptionNotFound) {
		t.Fatalf("another developer's subscription: %v", err)
	}
	pending := s.subscribe(s.bruno, "gold")
	if _, err := s.svc.IssueKey(ctx, pending.ID, s.bruno); !errors.Is(err, ErrSubscriptionNotActive) {
		t.Fatalf("a pending subscription: %v", err)
	}
	console, err := s.svc.Create(ctx, &model.CreateSubscriptionRequest{ConsumerUsername: "alice", ApiDefinitionID: s.api, PlanID: "gold"}, s.ana)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.IssueKey(ctx, console.ID, s.ana); !errors.Is(err, ErrSubscriptionNotFound) {
		t.Fatalf("a console subscription: %v", err)
	}
	if _, err := s.svc.IssueKey(ctx, uuid.New(), s.ana); !errors.Is(err, ErrSubscriptionNotFound) {
		t.Fatalf("no subscription: %v", err)
	}
}

// The plan asked for is one the API offers, when asked for and again when
// approved, and it exists in every environment the API is published to.
func TestPortalPlansAreCheckedOnRequestAndOnApproval(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	if _, err := s.svc.SubscribeFromPortal(ctx, s.api, "silver", "", s.ana); !errors.Is(err, ErrPlanNotOffered) {
		t.Fatalf("a plan the API does not offer: %v", err)
	}
	if _, err := s.svc.SubscribeFromPortal(ctx, s.api, "", "", s.ana); !errors.Is(err, ErrPlanNotOffered) {
		t.Fatalf("no plan: %v", err)
	}
	sub := s.subscribe(s.ana, "gold")
	s.offer(s.api, "silver")
	if _, err := s.svc.Approve(ctx, sub.ID, s.admin); !errors.Is(err, ErrPlanNotOffered) {
		t.Fatalf("approving a plan no longer offered: %v", err)
	}
	if got, _ := s.subs.GetByID(ctx, sub.ID); got.Status != model.SubscriptionPending {
		t.Fatalf("status after the refused approval: %s", got.Status)
	}
	s.offer(s.api, "gold", "silver")
	if err := s.clients[s.prod].Delete(ctx, "consumer_groups", "gold"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.Approve(ctx, sub.ID, s.admin); !errors.Is(err, ErrPlanMissing) {
		t.Fatalf("approving a plan missing in prod: %v", err)
	}
	if err := s.svc.SetOfferedPlans(ctx, s.api, []string{"gold"}); !errors.Is(err, ErrPlanMissing) {
		t.Fatalf("offering a plan missing in prod: %v", err)
	}
}

// Leaving an environment takes the consumer away there; a deployment whose
// service changed binds it to the new one.
func TestDeploymentsMoveThePortalConsumers(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.approved(s.ana)
	s.issue(sub, s.ana)
	if err := s.deploys.DeleteByAPIAndEnv(ctx, s.api, s.prod); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.ProvisionAPI(ctx, s.api); err != nil {
		t.Fatal(err)
	}
	if c := s.consumer(s.prod, sub.ConsumerUsername); c != nil {
		t.Fatalf("prod, after the API left it: %v", c)
	}
	s.publish(s.api, s.staging, "svc-staging-2")
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if c := s.consumer(s.staging, sub.ConsumerUsername); labelOf(c, "_fuseone_service") != "svc-staging-2" {
		t.Fatalf("staging, after its service changed: %v", c)
	}
}

// failingClient answers every request with 503.
func failingClient() *APISIXClient {
	return NewAPISIXClientWith(roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody, Request: r,
			Header: http.Header{}}, nil
	}), zap.NewNop())
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// What could not be written is left to the worker, which settles it once,
// and then writes nothing more.
func TestAFailedEnvironmentIsLeftToTheWorker(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.approved(s.ana)
	prod := s.clients[s.prod]
	s.clients[s.prod] = failingClient()
	k := s.issue(sub, s.ana)
	if k.Pending != 1 {
		t.Fatalf("pending environments: %d, want 1", k.Pending)
	}
	if got := s.holders(k.Key); len(got) != 1 {
		t.Fatalf("held by %v, want staging alone", got)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	s.clients[s.prod] = prod
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.holders(k.Key); len(got) != 2 {
		t.Fatalf("after the worker, held by %v", got)
	}
	var writes int
	store := NewStoreAdminClient(s.store, s.prod, nil, zap.NewNop()).store
	s.clients[s.prod] = NewAPISIXClientWith(roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			writes++
		}
		return store.RoundTrip(r)
	}), zap.NewNop())
	s.poolExec(`UPDATE portal_credentials SET dirty = TRUE WHERE subscription_id = $1`, sub.ID)
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if writes != 0 {
		t.Fatalf("a consumer already as it should be was written again: %d writes", writes)
	}
	// a suspension that cannot reach prod is told, and finished by the worker
	s.clients[s.prod] = failingClient()
	if _, err := s.svc.Suspend(ctx, sub.ID); err == nil {
		t.Fatal("a suspension left unfinished in prod was not told")
	}
	if got, _ := s.subs.GetByID(ctx, sub.ID); got.Status != model.SubscriptionSuspended {
		t.Fatalf("status: %s", got.Status)
	}
	s.clients[s.prod] = prod
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.holders(k.Key); len(got) != 0 {
		t.Fatalf("suspended, after the worker, held by %v", got)
	}
}

// A deleted API's portal consumers are taken away, and then their
// credential.
func TestADeletedAPITakesItsPortalConsumersAway(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.approved(s.ana)
	k := s.issue(sub, s.ana)
	s.poolExec(`DELETE FROM api_definitions WHERE id = $1`, s.api)
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.holders(k.Key); len(got) != 0 {
		t.Fatalf("after the API's deletion, held by %v", got)
	}
	if cred, err := s.subs.PortalCredential(ctx, sub.ID); err != nil || cred != nil {
		t.Fatalf("credential after its consumers went: %+v, %v", cred, err)
	}
}

// The key appears in no log line, even when its writes fail.
func TestPortalKeysStayOutOfTheLogs(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.approved(s.ana)
	s.clients[s.prod] = failingClient()
	k := s.issue(sub, s.ana)
	_ = s.svc.RetryReleases(ctx)
	for _, e := range s.logs.All() {
		line := e.Message
		for _, f := range e.Context {
			line += " " + f.String + " " + f.Key
			if f.Interface != nil {
				if err, ok := f.Interface.(error); ok {
					line += " " + err.Error()
				}
			}
		}
		if strings.Contains(line, k.Key) {
			t.Fatalf("the key is logged: %s", line)
		}
	}
	cred, err := s.subs.PortalCredential(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cred.KeySealed, k.Key) {
		t.Fatal("the key is stored in the clear")
	}
}

// The operator's subscriptions keep their behaviour: their consumer gets
// the plan, and no consumer of their own.
func TestConsoleSubscriptionsAreLeftAsTheyWere(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	for _, env := range s.envs {
		if _, err := s.clients[env].Update(ctx, "consumers", "alice", json.RawMessage(`{"username":"alice"}`)); err != nil {
			t.Fatal(err)
		}
	}
	sub, err := s.svc.Create(ctx, &model.CreateSubscriptionRequest{ConsumerUsername: "alice", ApiDefinitionID: s.api, PlanID: "silver"}, s.admin)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Origin != model.SubscriptionFromConsole {
		t.Fatalf("origin %q", sub.Origin)
	}
	if _, err := s.svc.Approve(ctx, sub.ID, s.admin); err != nil {
		t.Fatalf("a console subscription to a plan the portal does not offer: %v", err)
	}
	for env, want := range map[uuid.UUID]any{s.staging: "silver", s.prod: "silver", s.def: nil} {
		if got := s.consumer(env, "alice")["group_id"]; got != want {
			t.Errorf("alice's group in %s: %v, want %v", env, got, want)
		}
		if c := s.consumer(env, "alice"); labelOf(c, "_fuseone_service") != nil {
			t.Errorf("alice bound to a service in %s: %v", env, c)
		}
	}
	if cred, err := s.subs.PortalCredential(ctx, sub.ID); err != nil || cred != nil {
		t.Fatalf("a console subscription has a portal credential: %+v, %v", cred, err)
	}
}

// refusingConsumerWrites is env's store, refusing every consumer write.
func (s *portalSetup) refusingConsumerWrites(env uuid.UUID) *APISIXClient {
	store := NewStoreAdminClient(s.store, env, nil, zap.NewNop()).store
	return NewAPISIXClientWith(roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/consumers/") {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody, Request: r,
				Header: http.Header{}}, nil
		}
		return store.RoundTrip(r)
	}), zap.NewNop())
}

// A new key that cannot be written somewhere takes the consumer away
// there: the old key is accepted nowhere, until the worker brings the new
// one.
func TestARotationThatCannotBeWrittenRetiresTheOldKeyThere(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.approved(s.ana)
	old := s.issue(sub, s.ana)
	prod := s.clients[s.prod]
	s.clients[s.prod] = s.refusingConsumerWrites(s.prod)
	next := s.issue(sub, s.ana)
	if next.Pending != 1 {
		t.Fatalf("pending environments: %d, want 1", next.Pending)
	}
	if got := s.holders(old.Key); len(got) != 0 {
		t.Fatalf("the old key is still held by %v", got)
	}
	if got := s.holders(next.Key); len(got) != 1 {
		t.Fatalf("the new key is held by %v, want staging alone", got)
	}
	s.clients[s.prod] = prod
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.holders(next.Key); len(got) != 2 {
		t.Fatalf("after the worker, the new key is held by %v", got)
	}
}

func TestARestoreIsFollowedByThePortalConsumersOfEverySubscription(t *testing.T) {
	s := newPortalSetup(t)
	ctx := context.Background()
	sub := s.approved(s.ana)
	key := s.issue(sub, s.ana)
	name := "dev-" + sub.ID.String()
	// A restore replaces the store: the consumer is gone from one
	// environment and the other holds a key it no longer should.
	if _, err := s.store.Delete(ctx, s.prod, "consumers", name); err != nil {
		t.Fatal(err)
	}
	stale := s.consumer(s.staging, name)
	stale["plugins"] = map[string]any{"key-auth": map[string]any{"key": "fo_restored"}}
	raw, _ := json.Marshal(stale)
	if _, err := s.store.Put(ctx, s.staging, "consumers", name, raw); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.ReconcilePortalConsumers(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.holders(key.Key); len(got) != 2 {
		t.Fatalf("after the restore, the key is held by %v, want both environments", got)
	}
	if got := s.holders("fo_restored"); len(got) != 0 {
		t.Fatalf("the restored key is still held by %v", got)
	}
}
