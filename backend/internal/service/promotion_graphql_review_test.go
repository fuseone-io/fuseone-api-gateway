// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
)

func reviewAddGraphQL(t *testing.T, def, operation string) string {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(def), &obj); err != nil {
		t.Fatal(err)
	}
	entry := obj["flows"].([]any)[0].(map[string]any)["entrypoint"].(map[string]any)
	entry["graphql"] = map[string]any{"operation": operation, "name": "GetUser", "root_fields": []string{"user"}}
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// A legacy source can hold a deployment from before the refusal was added,
// with a filter the gateway cannot apply. Clearing the editor does not make
// that stored snapshot safe to publish.
func TestReviewGraphQLInSnapshotOnly(t *testing.T) {
	f, _ := newPromotionFixture(t)
	dep, err := f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, f.src)
	if err != nil || dep == nil {
		t.Fatal(err)
	}
	unsafe := reviewAddGraphQL(t, string(dep.DefinitionSnapshot), "subscription")
	if _, err = f.pool.Exec(f.ctx, "UPDATE api_deployments SET definition_snapshot=$1::jsonb WHERE id=$2", unsafe, dep.ID); err != nil {
		t.Fatal(err)
	}
	p, err := f.promotions.Create(f.ctx, &model.CreatePromotionRequest{ApiDefinitionID: f.api.ID, SourceEnvID: f.src, TargetEnvID: f.dst}, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.promotions.Review(f.ctx, p.ID, "approve", f.user, ""); err != nil {
		t.Fatal(err)
	}
	_, err = f.promotions.Execute(f.ctx, p.ID, f.user)
	if !errors.Is(err, ErrGraphQLMatchInvalid) {
		t.Errorf("expected refused GraphQL snapshot, got %v", err)
	}
	if r, s := f.list(t, f.dst, "routes"), f.list(t, f.dst, "services"); len(r) != 0 || len(s) != 0 {
		t.Errorf("target writes: routes=%d services=%d", len(r), len(s))
	}
	if dep, err = f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, f.dst); err != nil || dep != nil {
		t.Errorf("target deployment=%v err=%v", dep != nil, err)
	}
	if p, err = f.promotions.GetByID(f.ctx, p.ID); err != nil || p == nil || p.Status != model.PromotionFailed {
		t.Errorf("expected failed promotion: %v", err)
	}
}

func TestReviewGraphQLInEditorOnly(t *testing.T) {
	f, p := newPromotionFixture(t)
	f.edit(t, func(def string) string { return reviewAddGraphQL(t, def, "subscription") })
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	if r := f.list(t, f.dst, "routes"); len(r) != 1 || !strings.Contains(string(r[0]), "/orders/list") {
		t.Fatalf("expected reviewed route, got %d routes", len(r))
	}
	if cur, err := f.defs.GetByID(f.ctx, f.api.ID); err != nil || cur == nil || !strings.Contains(string(cur.Definition), "GetUser") || cur.SyncStatus == "synced" {
		t.Fatal("GraphQL edit lost or marked synced", err)
	}
}
