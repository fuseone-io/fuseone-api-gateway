// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// portalAPI: an API published to one environment, visible on the portal,
// with the plans gold (1000 requests a day) and internal there; two
// developers, signed in by the user id each request names.
type portalAPI struct {
	t         *testing.T
	r         *gin.Engine
	svc       *service.SubscriptionService
	h         *PortalHandler
	pool      *pgxpool.Pool
	api       uuid.UUID
	ana, rui  uuid.UUID
	admin     uuid.UUID
	portalEnv uuid.UUID
}

func newPortalAPI(t *testing.T) *portalAPI {
	t.Helper()
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	p := &portalAPI{t: t, pool: pool}
	p.portalEnv = testdb.Env(t, pool, "portal-handler")
	store := repository.NewGatewayConfigRepository(pool)
	clients := noticeClients{}
	rows, err := pool.Query(ctx, `SELECT id FROM environments`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var env uuid.UUID
		if err := rows.Scan(&env); err != nil {
			t.Fatal(err)
		}
		clients[env] = service.NewStoreAdminClient(store, env, nil, zap.NewNop())
	}
	rows.Close()
	groups := map[string]string{
		"gold":     `{"desc":"Gold","plugins":{"limit-count":{"count":1000,"time_window":86400}}}`,
		"internal": `{"plugins":{}}`,
	}
	for id, body := range groups {
		if _, err := clients[p.portalEnv].Update(ctx, "consumer_groups", id, json.RawMessage(body)); err != nil {
			t.Fatal(err)
		}
	}
	deploys := repository.NewApiDeploymentRepository(pool)
	subs := repository.NewSubscriptionRepository(pool)
	p.svc = service.NewSubscriptionService(subs, deploys, repository.NewEnvironmentRepository(pool), clients, zap.NewNop()).
		WithPortalKeys(service.NewCryptoService("portal-handler-secret"))
	if err := pool.QueryRow(ctx, `INSERT INTO api_definitions (name, definition, portal_visible, lifecycle_status)
		VALUES ('orders', '{}', true, 'active') RETURNING id`).Scan(&p.api); err != nil {
		t.Fatal(err)
	}
	if _, err := deploys.Upsert(ctx, p.api, p.portalEnv, "svc-orders", []string{"r"}, json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]*uuid.UUID{"ana": &p.ana, "rui": &p.rui} {
		if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, display_name, password_hash, role_id)
			SELECT $1::text, $1::text || '@example.com', $1::text, 'x', id FROM roles WHERE name = 'developer' RETURNING id`, name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE username = 'admin'`).Scan(&p.admin); err != nil {
		t.Fatal(err)
	}
	log := zap.NewNop()
	h := NewPortalHandler(repository.NewPortalRepository(pool), repository.NewUserRepository(pool), p.svc, nil,
		middleware.NewAuditLogger(repository.NewAuditRepository(pool), log), log)
	p.h = h
	gin.SetMode(gin.TestMode)
	p.r = gin.New()
	as := func(c *gin.Context) {
		if id, err := uuid.Parse(c.GetHeader("X-Test-User")); err == nil {
			c.Set(string(middleware.UserIDKey), id)
		}
	}
	p.r.GET("/apis", h.ListAPIs)
	p.r.GET("/apis/:id", h.GetAPI)
	p.r.POST("/apis/:id/subscribe", as, h.Subscribe)
	p.r.GET("/my/subscriptions", as, h.ListMySubscriptions)
	p.r.POST("/my/subscriptions/:id/key", as, h.IssueKey)
	p.r.GET("/admin/apis/:id/portal", as, h.GetPortalSettings)
	p.r.PATCH("/admin/apis/:id/portal", as, h.UpdatePortalSettings)
	return p
}

func (p *portalAPI) do(user uuid.UUID, method, path string, body any) *httptest.ResponseRecorder {
	p.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if user != uuid.Nil {
		req.Header.Set("X-Test-User", user.String())
	}
	w := httptest.NewRecorder()
	p.r.ServeHTTP(w, req)
	return w
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var body struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %v", w.Body, err)
	}
	return body.Data
}

// The operator chooses the plans an API offers; the portal shows them,
// with their limits, and a developer subscribes to one of them alone.
func TestThePortalOffersTheAPIsPlans(t *testing.T) {
	p := newPortalAPI(t)
	if w := p.do(p.admin, "PATCH", "/admin/apis/"+p.api.String()+"/portal",
		gin.H{"portal_visible": true, "plans": []string{"gold", "nowhere"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("a plan missing where the API is published: %d %s", w.Code, w.Body)
	}
	if w := p.do(p.admin, "PATCH", "/admin/apis/"+p.api.String()+"/portal",
		gin.H{"portal_visible": true, "plans": []string{"gold"}}); w.Code != http.StatusOK {
		t.Fatalf("offering gold: %d %s", w.Code, w.Body)
	}
	settings := decode[map[string]any](t, p.do(p.admin, "GET", "/admin/apis/"+p.api.String()+"/portal", nil))
	if plans, _ := settings["plans"].([]any); len(plans) != 1 || plans[0] != "gold" {
		t.Fatalf("settings: %v", settings)
	}
	detail := decode[struct {
		Plans []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			QuotaDay int    `json:"quota_day"`
		} `json:"plans"`
	}](t, p.do(uuid.Nil, "GET", "/apis/"+p.api.String(), nil))
	if len(detail.Plans) != 1 || detail.Plans[0].ID != "gold" || detail.Plans[0].QuotaDay != 1000 {
		t.Fatalf("plans shown: %+v", detail.Plans)
	}
	list := decode[[]struct {
		PlanCount int `json:"plan_count"`
	}](t, p.do(uuid.Nil, "GET", "/apis", nil))
	if len(list) != 1 || list[0].PlanCount != 1 {
		t.Fatalf("catalog: %+v", list)
	}
	if w := p.do(p.ana, "POST", "/apis/"+p.api.String()+"/subscribe", gin.H{"plan_id": "internal"}); w.Code != http.StatusBadRequest {
		t.Fatalf("subscribing to a plan the API does not offer: %d %s", w.Code, w.Body)
	}
	w := p.do(p.ana, "POST", "/apis/"+p.api.String()+"/subscribe", gin.H{"plan_id": "gold"})
	if w.Code != http.StatusCreated {
		t.Fatalf("subscribing: %d %s", w.Code, w.Body)
	}
	if w := p.do(p.ana, "POST", "/apis/"+p.api.String()+"/subscribe", gin.H{"plan_id": "gold"}); w.Code != http.StatusConflict {
		t.Fatalf("subscribing twice: %d %s", w.Code, w.Body)
	}
}

// A developer issues the key of their active subscription: it is in that
// answer alone, never cached nor listed; another developer cannot.
func TestADeveloperIssuesTheKeyOfTheirSubscription(t *testing.T) {
	p := newPortalAPI(t)
	ctx := context.Background()
	if err := p.svc.SetOfferedPlans(ctx, p.api, []string{"gold"}); err != nil {
		t.Fatal(err)
	}
	sub := decode[struct {
		ID uuid.UUID `json:"id"`
	}](t, p.do(p.ana, "POST", "/apis/"+p.api.String()+"/subscribe", gin.H{"plan_id": "gold"}))
	keyPath := "/my/subscriptions/" + sub.ID.String() + "/key"
	if w := p.do(p.ana, "POST", keyPath, nil); w.Code != http.StatusConflict {
		t.Fatalf("a key before approval: %d %s", w.Code, w.Body)
	}
	if _, err := p.svc.Approve(ctx, sub.ID, p.admin); err != nil {
		t.Fatal(err)
	}
	if w := p.do(p.rui, "POST", keyPath, nil); w.Code != http.StatusNotFound {
		t.Fatalf("another developer's key: %d %s", w.Code, w.Body)
	}
	if w := p.do(uuid.Nil, "POST", keyPath, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d %s", w.Code, w.Body)
	}
	w := p.do(p.ana, "POST", keyPath, nil)
	if w.Code != http.StatusCreated || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("issuing: %d %v %s", w.Code, w.Header(), w.Body)
	}
	issued := decode[struct {
		Key         string `json:"key"`
		Pending     int    `json:"pending_environments"`
		Unconfirmed *int   `json:"unconfirmed_environments"`
	}](t, w)
	// No capability view here: the count is answered all the same.
	if !strings.HasPrefix(issued.Key, "fo_") || issued.Pending != 0 || issued.Unconfirmed == nil {
		t.Fatalf("issued: %+v", issued)
	}
	mine := p.do(p.ana, "GET", "/my/subscriptions", nil)
	if strings.Contains(mine.Body.String(), issued.Key) {
		t.Fatalf("the key is listed: %s", mine.Body)
	}
	listed := decode[[]struct {
		ID     uuid.UUID `json:"id"`
		HasKey bool      `json:"has_key"`
		Plan   string    `json:"plan_name"`
		API    string    `json:"api_name"`
	}](t, mine)
	if len(listed) != 1 || listed[0].ID != sub.ID || !listed[0].HasKey || listed[0].Plan != "gold" || listed[0].API != "orders" {
		t.Fatalf("my subscriptions: %+v", listed)
	}
	if theirs := decode[[]any](t, p.do(p.rui, "GET", "/my/subscriptions", nil)); len(theirs) != 0 {
		t.Fatalf("another developer lists: %v", theirs)
	}
	again := decode[struct {
		Key string `json:"key"`
	}](t, p.do(p.ana, "POST", keyPath, nil))
	if again.Key == issued.Key || again.Key == "" {
		t.Fatalf("a second key: %q after %q", again.Key, issued.Key)
	}
}

func TestPortalSettingsPlansOnly(t *testing.T) {
	p := newPortalAPI(t)
	path := "/admin/apis/" + p.api.String() + "/portal"
	for _, body := range []gin.H{
		{"portal_visible": true, "portal_categories": []string{"orders"}, "openapi_spec": "demo-spec"},
		{"plans": []string{"gold"}},
	} {
		if w := p.do(p.admin, "PATCH", path, body); w.Code != http.StatusOK {
			t.Fatalf("patch: %d %s", w.Code, w.Body)
		}
	}
	settings := decode[map[string]any](t, p.do(p.admin, "GET", path, nil))
	categories, _ := settings["portal_categories"].([]any)
	if settings["portal_visible"] != true || settings["openapi_spec"] != "demo-spec" || len(categories) != 1 || categories[0] != "orders" {
		t.Fatalf("setting plans changed other settings: %v", settings)
	}
	if w := p.do(p.admin, "PATCH", path, gin.H{"portal_visible": false, "portal_categories": []string{}, "openapi_spec": ""}); w.Code != http.StatusOK {
		t.Fatalf("clear: %d", w.Code)
	}
	settings = decode[map[string]any](t, p.do(p.admin, "GET", path, nil))
	plans, _ := settings["plans"].([]any)
	categories, _ = settings["portal_categories"].([]any)
	if settings["portal_visible"] != false || settings["openapi_spec"] != "" || len(categories) != 0 || len(plans) != 1 || plans[0] != "gold" {
		t.Fatalf("clearing settings changed plans: %v", settings)
	}
}
