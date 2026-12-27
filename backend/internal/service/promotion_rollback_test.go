// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
)

// deployTarget deploys def to the target as it is, as a deploy made outside
// the promotion would.
func (f promotionFixture) deployTarget(t *testing.T, def string) {
	t.Helper()
	if _, err := f.apis.DeploySnapshot(f.ctx, f.api.ID, f.dst, &f.user, json.RawMessage(def)); err != nil {
		t.Fatal(err)
	}
}

func (f promotionFixture) targetNode(t *testing.T) string {
	t.Helper()
	services := f.list(t, f.dst, "services")
	if len(services) != 1 {
		t.Fatalf("target services: %s", services)
	}
	for _, node := range []string{"approved:80", "later:80", "third:80"} {
		if strings.Contains(string(services[0]), node) {
			return node
		}
	}
	t.Fatalf("no known node in %s", services[0])
	return ""
}

func (f promotionFixture) get(t *testing.T, p *model.PromotionRequest) *model.PromotionRequest {
	t.Helper()
	got, err := f.promotions.GetByID(f.ctx, p.ID)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	return got
}

func (f promotionFixture) promote(t *testing.T) *model.PromotionRequest {
	t.Helper()
	p, err := f.promotions.Create(f.ctx, &model.CreatePromotionRequest{ApiDefinitionID: f.api.ID, SourceEnvID: f.src, TargetEnvID: f.dst}, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.promotions.Review(f.ctx, p.ID, "approve", f.user, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	return f.get(t, p)
}

func (f promotionFixture) originalDefinition(t *testing.T) string {
	t.Helper()
	cur, err := f.defs.GetByID(f.ctx, f.api.ID)
	if err != nil {
		t.Fatal(err)
	}
	return string(cur.Definition)
}

func state(p *model.PromotionRequest) string {
	if p.TargetPrevious == nil {
		return "<null>"
	}
	return *p.TargetPrevious
}

func TestRollbackRedeploysTheTargetsPreviousSnapshot(t *testing.T) {
	f, p := newPromotionFixture(t)
	def := f.originalDefinition(t)
	f.deployTarget(t, laterNode(def))
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	if got := f.get(t, p); got.Status != model.PromotionDeployed || state(got) != model.TargetPreviousSnapshot {
		t.Fatalf("after execute: %s, previous %s", got.Status, state(got))
	}
	if n := f.targetNode(t); n != "approved:80" {
		t.Fatalf("target after execute: %s", n)
	}

	got, err := f.promotions.Rollback(f.ctx, p.ID, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.PromotionRolledBack || got.RolledBackBy == nil || *got.RolledBackBy != f.user || got.RolledBackAt == nil {
		t.Fatalf("after rollback: %+v", got)
	}
	if n := f.targetNode(t); n != "later:80" {
		t.Fatalf("target after rollback: %s", n)
	}
	if d, _ := f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, f.dst); d == nil || !strings.Contains(string(d.DefinitionSnapshot), "later:80") {
		t.Fatalf("target deployment record: %+v", d)
	}
	// the editable definition and the source are not the rollback's
	if cur := f.originalDefinition(t); cur != def {
		t.Fatalf("editable definition changed: %s", cur)
	}
	if s := f.list(t, f.src, "services"); len(s) != 1 || !strings.Contains(string(s[0]), "approved:80") {
		t.Fatalf("source services: %s", s)
	}
	// a promotion is rolled back once
	if _, err := f.promotions.Rollback(f.ctx, p.ID, f.user); !errors.Is(err, ErrRollbackUnavailable) {
		t.Fatalf("second rollback: %v", err)
	}
}

func TestRollbackIsRefusedWhenThereIsNothingToGoBackTo(t *testing.T) {
	t.Run("not deployed", func(t *testing.T) {
		f, p := newPromotionFixture(t)
		if _, err := f.promotions.Rollback(f.ctx, p.ID, f.user); !errors.Is(err, ErrRollbackUnavailable) {
			t.Fatalf("rollback of an approved promotion: %v", err)
		}
		if got := f.get(t, p); got.Status != model.PromotionApproved {
			t.Fatalf("status %s", got.Status)
		}
	})
	t.Run("first deployment to the target", func(t *testing.T) {
		f, p := newPromotionFixture(t)
		if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
			t.Fatal(err)
		}
		if got := f.get(t, p); state(got) != model.TargetPreviousNone {
			t.Fatalf("previous %s", state(got))
		}
		if _, err := f.promotions.Rollback(f.ctx, p.ID, f.user); !errors.Is(err, ErrRollbackUnavailable) {
			t.Fatalf("rollback: %v", err)
		}
		if n := f.targetNode(t); n != "approved:80" {
			t.Fatalf("target: %s", n)
		}
	})
	t.Run("previous state not recorded", func(t *testing.T) {
		f, p := newPromotionFixture(t)
		f.deployTarget(t, laterNode(f.originalDefinition(t)))
		if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
			t.Fatal(err)
		}
		// as a promotion deployed before the previous state was kept
		if _, err := f.pool.Exec(f.ctx, `UPDATE promotion_requests
			SET target_previous_state = NULL, target_previous_snapshot = NULL WHERE id = $1`, p.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.promotions.Rollback(f.ctx, p.ID, f.user); !errors.Is(err, ErrRollbackUnavailable) {
			t.Fatalf("rollback: %v", err)
		}
	})
	t.Run("unknown promotion", func(t *testing.T) {
		f, _ := newPromotionFixture(t)
		if _, err := f.promotions.Rollback(f.ctx, f.user, f.user); !errors.Is(err, ErrPromotionNotFound) {
			t.Fatalf("rollback: %v", err)
		}
	})
}

// A rollback undoes the promotion, not what came after it.
func TestRollbackIsRefusedOnceTheTargetMovedOn(t *testing.T) {
	t.Run("a later deploy", func(t *testing.T) {
		f, p := newPromotionFixture(t)
		def := f.originalDefinition(t)
		f.deployTarget(t, laterNode(def))
		if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
			t.Fatal(err)
		}
		f.deployTarget(t, strings.Replace(def, "approved:80", "third:80", 1))
		if _, err := f.promotions.Rollback(f.ctx, p.ID, f.user); !errors.Is(err, ErrRollbackUnavailable) {
			t.Fatalf("rollback: %v", err)
		}
		if n := f.targetNode(t); n != "third:80" {
			t.Fatalf("target: %s", n)
		}
		if got := f.get(t, p); got.Status != model.PromotionDeployed {
			t.Fatalf("status %s", got.Status)
		}
	})
	t.Run("a later promotion of the same snapshot", func(t *testing.T) {
		f, first := newPromotionFixture(t)
		f.deployTarget(t, laterNode(f.originalDefinition(t)))
		if _, err := f.promotions.Execute(f.ctx, first.ID, f.user); err != nil {
			t.Fatal(err)
		}
		second := f.promote(t)
		if _, err := f.promotions.Rollback(f.ctx, first.ID, f.user); !errors.Is(err, ErrRollbackUnavailable) {
			t.Fatalf("rollback of the first: %v", err)
		}
		// the latest goes back to the first's, then the first to before it
		if _, err := f.promotions.Rollback(f.ctx, second.ID, f.user); err != nil {
			t.Fatal(err)
		}
		if n := f.targetNode(t); n != "approved:80" {
			t.Fatalf("target after the second's rollback: %s", n)
		}
		if _, err := f.promotions.Rollback(f.ctx, first.ID, f.user); err != nil {
			t.Fatal(err)
		}
		if n := f.targetNode(t); n != "later:80" {
			t.Fatalf("target after the first's rollback: %s", n)
		}
	})
}

// A previous snapshot the gateway can no longer run is refused as a deploy
// of it would be, and the promotion stays deployed.
func TestRollbackOfAnUnsupportedSnapshotKeepsThePromotion(t *testing.T) {
	f, p := newPromotionFixture(t)
	var def map[string]any
	if err := json.Unmarshal([]byte(f.originalDefinition(t)), &def); err != nil {
		t.Fatal(err)
	}
	def["flows"].([]any)[0].(map[string]any)["policies"] = []any{map[string]any{"name": "datadog", "enabled": true, "config": map[string]any{}}}
	legacy, _ := json.Marshal(def)
	if _, err := f.deps.Upsert(f.ctx, f.api.ID, f.dst, "s", []string{"r"}, legacy, &f.user); err != nil {
		t.Fatal(err)
	}
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	if _, err := f.promotions.Rollback(f.ctx, p.ID, f.user); !errors.Is(err, ErrUnsupportedPlugin) {
		t.Fatalf("rollback: %v", err)
	}
	if got := f.get(t, p); got.Status != model.PromotionDeployed {
		t.Fatalf("status %s", got.Status)
	}
	if n := f.targetNode(t); n != "approved:80" {
		t.Fatalf("target: %s", n)
	}
}

// Executions of one promotion that race deploy it once: the others are
// refused without marking it failed.
func TestConcurrentExecutionsDeployOnce(t *testing.T) {
	f, p := newPromotionFixture(t)
	const n = 6
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = f.promotions.Execute(f.ctx, p.ID, f.user)
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else if !errors.Is(err, ErrPromotionNotApproved) {
			t.Errorf("execute: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d executions succeeded: %v", ok, errs)
	}
	if got := f.get(t, p); got.Status != model.PromotionDeployed || state(got) != model.TargetPreviousNone {
		t.Fatalf("status %s, previous %s", got.Status, state(got))
	}
}
