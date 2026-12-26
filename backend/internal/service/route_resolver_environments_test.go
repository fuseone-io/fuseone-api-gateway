// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
)

// routesAdmin is an APISIX Admin API listing the routes given (name -> id),
// or failing when down.
type routesAdmin struct {
	routes map[string]string
	down   atomic.Bool
}

func (a *routesAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if a.down.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	var items []string
	for name, id := range a.routes {
		items = append(items, fmt.Sprintf(`{"key":"/apisix/routes/%s","value":{"id":%q,"name":%q}}`, id, id, name))
	}
	fmt.Fprintf(w, `{"total":%d,"list":[%s]}`, len(items), strings.Join(items, ","))
}

func newRoutesEnv(t *testing.T, slug string, routes map[string]string, isDefault bool) (model.Environment, *routesAdmin, *APISIXClient) {
	t.Helper()
	admin := &routesAdmin{routes: routes}
	srv := httptest.NewServer(admin)
	t.Cleanup(srv.Close)
	env := model.Environment{ID: uuid.New(), Slug: slug, Engine: EngineAPISIX, AdminURL: srv.URL, IsDefault: isDefault}
	return env, admin, NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
}

// The route names of every environment resolve, each listed through its
// own client, not only the default environment's.
func TestRouteResolverCoversEveryEnvironment(t *testing.T) {
	prod, _, prodClient := newRoutesEnv(t, "prod", map[string]string{"orders": "r-orders"}, true)
	staging, _, stagingClient := newRoutesEnv(t, "staging", map[string]string{"billing": "r-billing"}, false)
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{prod, staging}, adminClients{prod.ID: prodClient, staging.ID: stagingClient})
	r.Refresh(context.Background())
	for name, id := range map[string]string{"orders": "r-orders", "billing": "r-billing"} {
		if got := r.Resolve(name); got != id {
			t.Errorf("Resolve(%s) = %s, want %s", name, got, id)
		}
		if got := r.ReverseLookup(id); got != name {
			t.Errorf("ReverseLookup(%s) = %s, want %s", id, got, name)
		}
	}
}

// An environment whose Admin API is down keeps the routes it last had; the
// others are refreshed.
func TestRouteResolverKeepsAnUnreachableEnvironment(t *testing.T) {
	prod, prodAdmin, prodClient := newRoutesEnv(t, "prod", map[string]string{"orders": "r-orders"}, true)
	staging, stagingAdmin, stagingClient := newRoutesEnv(t, "staging", map[string]string{"billing": "r-billing"}, false)
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{prod, staging}, adminClients{prod.ID: prodClient, staging.ID: stagingClient})
	r.Refresh(context.Background())
	stagingAdmin.down.Store(true)
	prodAdmin.routes = map[string]string{"orders": "r-orders", "users": "r-users"}
	r.Refresh(context.Background())
	if got := r.Resolve("billing"); got != "r-billing" {
		t.Errorf("unreachable environment's route lost: Resolve(billing) = %s", got)
	}
	if got := r.Resolve("users"); got != "r-users" {
		t.Errorf("reachable environment not refreshed: Resolve(users) = %s", got)
	}
}

// The resolver gets each environment's client as it is now (ClientFor).
type recordingClients struct {
	adminClients
	seen []model.Environment
}

func (c *recordingClients) ClientFor(ctx context.Context, env model.Environment) (*APISIXClient, error) {
	c.seen = append(c.seen, env)
	return c.adminClients.ClientFor(ctx, env)
}

func TestRouteResolverUsesTheEnvironmentAsListed(t *testing.T) {
	prod, _, prodClient := newRoutesEnv(t, "prod", map[string]string{"orders": "r-orders"}, true)
	clients := &recordingClients{adminClients: adminClients{prod.ID: prodClient}}
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{prod}, clients)
	r.Refresh(context.Background())
	if len(clients.seen) != 1 || clients.seen[0].AdminURL != prod.AdminURL {
		t.Errorf("clients asked for %v", clients.seen)
	}
}

// The engine the external Prometheus backend reads metrics of is the
// default environment's.
func TestRouteResolverGatewayEngineIsTheDefaultEnvironments(t *testing.T) {
	prod, _, prodClient := newRoutesEnv(t, "prod", nil, true)
	staging, _, stagingClient := newRoutesEnv(t, "staging", nil, false)
	prod.Engine = EngineFuseoneGW
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{staging, prod}, adminClients{prod.ID: prodClient, staging.ID: stagingClient})
	if got := r.GatewayEngine(context.Background()); got != EngineFuseoneGW {
		t.Errorf("GatewayEngine = %s, want the default environment's %s", got, EngineFuseoneGW)
	}
}

// The scraper resolves through the resolver it is given (shared with the
// analytics backend), not one of its own on the fallback client.
func TestMetricsScraperUsesTheSharedResolver(t *testing.T) {
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.setRoutes(map[string]string{"orders": "r-orders"})
	s := NewMetricsScraper(&config.MetricsConfig{}, nil, nil, zap.NewNop())
	s.UseResolver(r)
	if got := s.routeResolver.Resolve("orders"); got != "r-orders" {
		t.Errorf("scraper resolver Resolve(orders) = %s", got)
	}
}

// fakeEnvQuerier is an environments store another replica can change.
type fakeEnvQuerier struct{ env model.Environment }

func (f *fakeEnvQuerier) GetByID(_ context.Context, id uuid.UUID) (*model.Environment, error) {
	if id != f.env.ID {
		return nil, nil
	}
	e := f.env
	return &e, nil
}
func (f *fakeEnvQuerier) GetDefault(context.Context) (*model.Environment, error) {
	e := f.env
	return &e, nil
}
func (f *fakeEnvQuerier) List(context.Context) ([]model.Environment, error) {
	return []model.Environment{f.env}, nil
}

// Another replica moved the environment's Admin API: GetClient (every
// handler's way to an environment) does not keep using the cached client
// for the old address.
func TestRegistryGetClientFollowsAChangeOnAnotherReplica(t *testing.T) {
	oldEnv, oldAdmin, _ := newRoutesEnv(t, "edge", map[string]string{"old": "r-old"}, true)
	movedEnv, _, _ := newRoutesEnv(t, "edge", map[string]string{"new": "r-new"}, true)
	store := &fakeEnvQuerier{env: oldEnv}
	registry := NewAPISIXClientRegistry(store, &config.APISIXConfig{}, zap.NewNop())
	if _, err := registry.GetClient(context.Background(), oldEnv.ID); err != nil {
		t.Fatal(err)
	}
	// the other replica saves the new address
	store.env.AdminURL = movedEnv.AdminURL
	oldAdmin.down.Store(true)
	client, err := registry.GetClient(context.Background(), oldEnv.ID)
	if err != nil {
		t.Fatal(err)
	}
	names, err := routeNames(context.Background(), client)
	if err != nil || names["new"] != "r-new" {
		t.Errorf("GetClient after the move listed %v (err %v): still the old address", names, err)
	}
}
