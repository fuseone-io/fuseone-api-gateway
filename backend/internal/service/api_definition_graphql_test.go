// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

type graphqlFixture struct {
	ctx   context.Context
	env   uuid.UUID
	store *repository.GatewayConfigRepository
	defs  *repository.ApiDefinitionRepository
	deps  *repository.ApiDeploymentRepository
	svc   *ApiDefinitionService
}

func newGraphQLFixture(t *testing.T) graphqlFixture {
	t.Helper()
	pool, _ := testdb.Pool(t)
	f := graphqlFixture{ctx: context.Background(), env: testdb.Env(t, pool, "gql")}
	reg := NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
	f.store = repository.NewGatewayConfigRepository(pool)
	reg.SetStore(f.store)
	f.defs = repository.NewApiDefinitionRepository(pool)
	f.deps = repository.NewApiDeploymentRepository(pool)
	f.svc = NewApiDefinitionService(f.defs, f.deps, reg, nil, zap.NewNop())
	return f
}

func (f graphqlFixture) api(t *testing.T, graphql string) *model.ApiDefinition {
	t.Helper()
	entry := `{"uri":"/graphql","methods":["POST"]`
	if graphql != "" {
		entry += `,"graphql":` + graphql
	}
	entry += `}`
	api := &model.ApiDefinition{Name: "example", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"example","endpoint":{"nodes":{"example:80":1}},` +
			`"flows":[{"id":"f1","name":"query","entrypoint":` + entry + `,"policies":[]}]}`)}
	if err := f.defs.Create(f.ctx, api); err != nil {
		t.Fatal(err)
	}
	return api
}

func (f graphqlFixture) count(t *testing.T, kind string) int {
	t.Helper()
	got, err := f.store.List(f.ctx, f.env, kind)
	if err != nil {
		t.Fatal(err)
	}
	return len(got)
}

// The gateway cannot match on GraphQL operations yet, and the deployer used
// to drop the filters: the route published took every operation on the path.
// A flow with a filter is refused before anything is written.
func TestDeployRefusesGraphQLMatching(t *testing.T) {
	for name, graphql := range map[string]string{
		"operation":   `{"operation":"query"}`,
		"name":        `{"name":"GetUser"}`,
		"root fields": `{"root_fields":["user"]}`,
		"all":         `{"operation":"query","name":"GetUser","root_fields":["user"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newGraphQLFixture(t)
			api := f.api(t, graphql)
			_, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil)
			if !errors.Is(err, ErrGraphQLMatchUnsupported) {
				t.Fatalf("deploy: %v", err)
			}
			if !strings.Contains(err.Error(), `"query"`) {
				t.Fatalf("error does not name the flow: %v", err)
			}
			if n, s := f.count(t, "routes"), f.count(t, "services"); n != 0 || s != 0 {
				t.Fatalf("written: %d routes, %d services", n, s)
			}
			if d, _ := f.deps.GetByAPIAndEnv(f.ctx, api.ID, f.env); d != nil {
				t.Fatal("deployment recorded")
			}
			if got, _ := f.defs.GetByID(f.ctx, api.ID); got.SyncStatus != "draft" {
				t.Fatalf("sync status %q", got.SyncStatus)
			}
		})
	}
}

// An API already deployed keeps its routes when a filter is added later.
func TestRedeployWithGraphQLMatchingKeepsTheRoutes(t *testing.T) {
	f := newGraphQLFixture(t)
	api := f.api(t, "")
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); err != nil {
		t.Fatal(err)
	}
	before, err := f.store.List(f.ctx, f.env, "routes")
	if err != nil || len(before) != 1 {
		t.Fatalf("routes %v %v", before, err)
	}
	cur, _ := f.defs.GetByID(f.ctx, api.ID)
	def := strings.Replace(string(cur.Definition), `"methods": ["POST"]`, `"methods": ["POST"], "graphql": {"operation": "mutation"}`, 1)
	if def == string(cur.Definition) {
		t.Fatalf("no methods in %s", cur.Definition)
	}
	if err := f.defs.Update(f.ctx, api.ID, cur.Name, cur.Description, json.RawMessage(def), "modified"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); !errors.Is(err, ErrGraphQLMatchUnsupported) {
		t.Fatalf("deploy: %v", err)
	}
	after, _ := f.store.List(f.ctx, f.env, "routes")
	if len(after) != 1 || string(after[0]) != string(before[0]) {
		t.Fatalf("routes changed: %s -> %s", before, after)
	}
}

// An empty filter, as the editor leaves it once cleared, deploys.
func TestDeployAcceptsAnEmptyGraphQLMatch(t *testing.T) {
	for name, graphql := range map[string]string{
		"empty object": `{}`,
		"empty fields": `{"operation":"","name":"","root_fields":[]}`,
		"null":         `null`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newGraphQLFixture(t)
			api := f.api(t, graphql)
			if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); err != nil {
				t.Fatalf("deploy: %v", err)
			}
			if n := f.count(t, "routes"); n != 1 {
				t.Fatalf("%d routes", n)
			}
		})
	}
}
