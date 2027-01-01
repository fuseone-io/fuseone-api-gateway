// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

// What the activation of an adhered API reads of the plans streams, and
// the projector's progress past a locked environment (P1b-4c).

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func (e *env) reportsOf(stream string) []repository.StreamReport {
	e.dps.mu.Lock()
	defer e.dps.mu.Unlock()
	st := e.dps.streams[uuid.MustParse(stream)]
	if st == nil {
		return nil
	}
	return append([]repository.StreamReport(nil), st.reports...)
}

// A report that confirms the lease it was sent records that lease's
// revision; any other records none.
func TestAReportRecordsTheLeaseItConfirms(t *testing.T) {
	e, fp := startPlans(t, nil)
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, _ := watchPlans(t, c)
	first := nextMsg(t, messages(t, stream), "first")
	bad := reviewACK(first)
	bad.Errors = []string{"route r9: script: x"}
	if err := confirm(t, c, bad); err != nil {
		t.Fatal(err)
	}
	if err := confirm(t, c, reviewACK(first)); err != nil {
		t.Fatal(err)
	}
	got := e.reportsOf(first.Stream)
	if len(got) != 2 || got[0].Lease != 0 || got[1].Lease != 7 {
		t.Fatalf("reports %+v", got)
	}
}

// A plain stream never confirms a lease.
func TestAPlainStreamRecordsNoLease(t *testing.T) {
	e, fp := startPlans(t, nil)
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, err := c.Watch(context.Background(), &pb.WatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	first := nextMsg(t, messages(t, stream), "first")
	if err := confirm(t, c, &pb.ApplyReport{Serving: first.Revision, ConfirmedAccessGeneration: 3, Stream: first.Stream}); err != nil {
		t.Fatal(err)
	}
	if got := e.reportsOf(first.Stream); len(got) != 1 || got[0].Lease != 0 {
		t.Fatalf("reports %+v", got)
	}
}

// With one environment's revision locked, the projector still brings the
// next one up, and the first once released.
func TestTheProjectorGoesPastALockedEnvironment(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx, stop := context.WithTimeout(t.Context(), 25*time.Second)
	defer stop()
	r := repository.NewPlanRepository(pool)
	r.SetProjectionLockWait(200 * time.Millisecond)
	for _, slug := range []string{"a", "b"} {
		id := testdb.Env(t, pool, slug)
		if _, err := pool.Exec(ctx, "UPDATE environments SET plans_offline_window_seconds=300, plans_window_accepted_at=NOW() WHERE id=$1", id); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Project(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "UPDATE environments SET plans_offline_window_seconds=600 WHERE id=$1", id); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := r.PendingProjections(ctx)
	if err != nil || len(pending) != 2 {
		t.Fatalf("initial state: %d pending, %v", len(pending), err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SELECT 1 FROM gateway_config_revisions WHERE environment_id=$1 FOR UPDATE", pending[0]); err != nil {
		t.Fatal(err)
	}
	workers, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		NewPlanProjector(r, 100*time.Millisecond, zap.NewNop()).Run(workers)
		close(done)
	}()
	defer func() { cancel(); <-done }()
	converged := func(id uuid.UUID) bool {
		s, err := r.LeaseState(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return s.Grantable() == nil
	}
	within(t, 3*time.Second, func() bool { return converged(pending[1]) }, "the second environment waited for the first")
	if converged(pending[0]) {
		t.Fatal("the locked environment converged")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	within(t, 3*time.Second, func() bool { return converged(pending[0]) }, "the first environment did not recover")
}
