// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

type reviewFailFirstDefault struct {
	repository.EnvironmentQuerier
	failed bool
}

func (q *reviewFailFirstDefault) GetDefault(ctx context.Context) (*model.Environment, error) {
	if !q.failed {
		q.failed = true
		return nil, errors.New("transient default lookup failure")
	}
	return q.EnvironmentQuerier.GetDefault(ctx)
}

func TestReviewFinal122DefaultLookup(t *testing.T) {
	f, _ := newPromotionFixture(t)
	f.edit(t, laterNode)
	rec, err := f.apis.registry.envRepo.GetDefault(f.ctx)
	if err != nil || rec == nil {
		t.Fatal("missing default", err)
	}
	q := &reviewFailFirstDefault{EnvironmentQuerier: f.apis.registry.envRepo}
	f.apis.registry.envRepo = q
	_, deployErr := f.apis.Deploy(f.ctx, f.api.ID, uuid.Nil, &f.user)
	if !q.failed {
		t.Fatal("default was not looked up")
	}
	dep, err := f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	def, err := f.defs.GetByID(f.ctx, f.api.ID)
	if err != nil || def == nil {
		t.Fatal(err)
	}
	r, s := f.list(t, rec.ID, "routes"), f.list(t, rec.ID, "services")
	if deployErr == nil && dep != nil && len(r) == 1 && len(s) == 1 {
		return
	} // a successful full retry
	if deployErr == nil || dep != nil || len(r) != 0 || len(s) != 0 || def.SyncStatus == "synced" {
		t.Fatalf("lookup failed: deploy=%v record=%v routes=%d services=%d status=%s", deployErr, dep != nil, len(r), len(s), def.SyncStatus)
	}
}

// Interleave a promotion to a previously empty target after Delete takes
// its deployment inventory. There are no artificial database errors.
func TestReviewFinal122DeleteOverlapsPromotion(t *testing.T) {
	f, p := newPromotionFixture(t)
	ctx, cancel := context.WithTimeout(f.ctx, 8*time.Second)
	defer cancel()
	entered := false
	var promotionErr error
	f.apis.registry.SetStore(reviewPromotionStore{f.store, func(w repository.Write) error {
		if w.Delete && w.Kind == "routes" && !entered {
			entered = true
			// The competing operation can be serialized or refused.
			other, stop := context.WithTimeout(f.ctx, 2*time.Second)
			defer stop()
			_, promotionErr = f.promotions.Execute(other, p.ID, f.user)
		}
		return nil
	}})
	delErr := f.apis.Delete(ctx, f.api.ID)
	if !entered {
		t.Fatal("the promotion was not interleaved")
	}
	if delErr != nil {
		// A conflict must retain the API and permit a clean retry.
		if api, err := f.defs.GetByID(ctx, f.api.ID); err != nil || api == nil {
			t.Fatal("lost API on failed deletion", err)
		}
		if err := f.apis.Delete(ctx, f.api.ID); err != nil {
			t.Fatalf("retry after %v: %v", delErr, err)
		}
	}
	api, err := f.defs.GetByID(ctx, f.api.ID)
	if err != nil || api != nil {
		t.Fatal("API not deleted", err)
	}
	for name, env := range map[string]uuid.UUID{"source": f.src, "target": f.dst} {
		r, s := f.list(t, env, "routes"), f.list(t, env, "services")
		if len(r) != 0 || len(s) != 0 {
			t.Fatalf("deleted API still live in %s: routes=%d services=%d delete=%v promote=%v", name, len(r), len(s), delErr, promotionErr)
		}
	}
}

// The route and the service are a unit within an environment. Failure of
// the second removal must keep the previous deployment available for retry.
func TestReviewFinal122RemoveFailure(t *testing.T) {
	f, _ := newPromotionFixture(t)
	failed := false
	f.apis.registry.SetStore(reviewPromotionStore{f.store, func(w repository.Write) error {
		if !failed && w.Delete && w.Kind == "services" {
			failed = true
			return errors.New("simulated service removal failure")
		}
		return nil
	}})
	before, err := f.store.Revision(f.ctx, f.src)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.apis.Delete(f.ctx, f.api.ID); err == nil || !failed {
		t.Fatal("expected failed removal", err)
	}
	after, err := f.store.Revision(f.ctx, f.src)
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, f.src)
	if err != nil {
		t.Fatal(err)
	}
	if r, s := f.list(t, f.src, "routes"), f.list(t, f.src, "services"); len(r) != 1 || len(s) != 1 || d == nil || after != before {
		t.Fatalf("failed removal: routes=%d services=%d deployment=%v revision=%d -> %d", len(r), len(s), d != nil, before, after)
	}
	if err = f.apis.Delete(f.ctx, f.api.ID); err != nil {
		t.Fatal(err)
	}
	if r, s := f.list(t, f.src, "routes"), f.list(t, f.src, "services"); len(r) != 0 || len(s) != 0 {
		t.Fatalf("after retry: routes=%d services=%d", len(r), len(s))
	}
}
