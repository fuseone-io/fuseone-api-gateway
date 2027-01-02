// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// CapabilityAPIPlans: the data plane enforces plans. Its stream gets the
// plans variant (the derived plan kinds with the generic ones), the access
// generation, and leases. Without it a stream is served as before.
const CapabilityAPIPlans = repository.CapabilityAPIPlans

// DefaultMaxVariantBytes bounds a plans snapshot as it is sent, before any
// compression.
const DefaultMaxVariantBytes = 32 << 20

// PlanSource is where a plans stream's configuration and lease state come
// from (repository.PlanRepository).
type PlanSource interface {
	PlanVariant(ctx context.Context, env uuid.UUID) (repository.PlanVariant, error)
	LeaseState(ctx context.Context, env uuid.UUID) (repository.LeaseState, error)
}

// OpenedPlans reads variants from src with their sealed certificate keys
// opened, as Opened does for snapshots.
func OpenedPlans(src PlanSource, sealer *sealing.Sealer, warn func(string)) PlanSource {
	if sealer == nil {
		sealer = sealing.New("\x00no GATEWAY_CONFIG_KEY")
	}
	return openedPlans{src, sealer, warn}
}

type openedPlans struct {
	src    PlanSource
	sealer *sealing.Sealer
	warn   func(string)
}

func (o openedPlans) PlanVariant(ctx context.Context, env uuid.UUID) (repository.PlanVariant, error) {
	v, err := o.src.PlanVariant(ctx, env)
	if err != nil {
		return v, err
	}
	var problems []string
	v.JSON, problems = o.sealer.OpenSnapshot(v.JSON)
	for _, p := range problems {
		o.warn("environment " + env.String() + ": " + p)
	}
	return v, nil
}

func (o openedPlans) LeaseState(ctx context.Context, env uuid.UUID) (repository.LeaseState, error) {
	return o.src.LeaseState(ctx, env)
}

// leaseOf is a lease for s: from the database's time of that read, for the
// accepted window.
func leaseOf(s repository.LeaseState, env uuid.UUID) *pb.AccessLease {
	return &pb.AccessLease{EnvironmentId: env.String(), ConfigRevision: uint64(s.ConfigRevision),
		AccessGeneration: uint64(s.Materialized), IssuedAtUnixMs: s.Now.UnixMilli(),
		NotAfterUnixMs: s.Now.Add(time.Duration(s.WindowSeconds) * time.Second).UnixMilli()}
}

// sameGrant tells that b, read later, still grants what a was sent for:
// the same revision and generation, of the same generation row, still
// grantable.
func sameGrant(a, b repository.LeaseState) bool {
	return b.Grantable() == nil && b.ConfigRevision == a.ConfigRevision &&
		b.Materialized == a.Materialized && b.Incarnation == a.Incarnation
}

// DefaultMaxHold bounds how long a revision published while the access
// projection is pending waits for it on a stream holding a confirmed
// lease (see holds). A projection normally lands within about a second.
const DefaultMaxHold = 5 * time.Second

// holds tells whether v, published while its projection is pending, may
// wait for it on a stream that leased sent: of the same generation row
// and materialized generation (the plan kinds served are v's), and with
// nothing that protects or restricts a call changed (v.Protection). An
// adhesion, a path brought under plans or any access rule goes at once.
func holds(v repository.PlanVariant, sent repository.LeaseState, protection [32]byte, leased bool) bool {
	return leased && v.State.HasGeneration && v.State.Incarnation == sent.Incarnation &&
		v.State.Materialized == sent.Materialized && v.Revision > sent.ConfigRevision &&
		v.Protection == protection
}

// planStream is the snapshot that actually received a lease on this
// stream, and its confirmation. Protected by the liveStream's turn.
type planStream struct {
	sent      repository.LeaseState
	leased    bool
	confirmed bool
}

// The list of partial failures is bounded at the gateway, so checking
// message prefixes cannot establish that protection was built in full.
func (p planStream) accepts(r *pb.ApplyReport) bool {
	return p.leased && r.Stream != "" && r.Serving != 0 && r.Refused == 0 &&
		r.Error == "" && len(r.Errors) == 0 &&
		r.Serving == uint64(p.sent.ConfigRevision) &&
		r.ConfirmedAccessGeneration == uint64(p.sent.Materialized)
}

// ProjectionStore is what the projector works on
// (repository.PlanRepository).
type ProjectionStore interface {
	PendingProjections(ctx context.Context) ([]uuid.UUID, error)
	Project(ctx context.Context, env uuid.UUID) (int64, error)
	// ProjectionInput moves with every write to env's access or
	// configuration: its desired generation and configuration revision.
	ProjectionInput(ctx context.Context, env uuid.UUID) (desired, revision int64, err error)
	SnapshotCapacity(ctx context.Context, env uuid.UUID) (repository.SnapshotCapacity, error)
}

// MaxProjectionWait bounds the wait between two projections of an
// environment over its budget.
const MaxProjectionWait = time.Minute

// overBudget is an environment whose projection was over the budget: what
// it was made from, how many times in a row, and when to try again.
type overBudget struct {
	input    [2]int64
	attempts int
	next     time.Time
}

// PlanProjector keeps each environment's plan projection up with its
// access generation. Replicas may run it together: a projection is stored
// only if its generation is still the one read.
type PlanProjector struct {
	store  ProjectionStore
	every  time.Duration
	logger *zap.Logger
	failed map[uuid.UUID]string
	// listing: the last error listing the pending environments, logged
	// once until it changes or clears.
	listing string
	// over: environments over the budget, each retried on its own wait.
	over map[uuid.UUID]*overBudget
	// alerted: the capacity level last logged for an environment (see
	// CapacityAlert).
	alerted map[uuid.UUID]string
	now     func() time.Time
	// jitter is a wait of d at most and d/2 at least, random per replica.
	jitter func(d time.Duration) time.Duration
}

func NewPlanProjector(store ProjectionStore, every time.Duration, logger *zap.Logger) *PlanProjector {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	var mu sync.Mutex
	return &PlanProjector{store: store, every: every, logger: logger, failed: map[uuid.UUID]string{},
		over: map[uuid.UUID]*overBudget{}, alerted: map[uuid.UUID]string{}, now: time.Now,
		jitter: func(d time.Duration) time.Duration {
			mu.Lock()
			defer mu.Unlock()
			return d/2 + time.Duration(rng.Int64N(int64(d/2)+1))
		}}
}

// Run projects the pending environments every interval until ctx ends.
func (p *PlanProjector) Run(ctx context.Context) {
	t := time.NewTicker(p.every)
	defer t.Stop()
	for {
		p.once(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (p *PlanProjector) once(ctx context.Context) {
	pending, err := p.store.PendingProjections(ctx)
	if err != nil {
		if ctx.Err() == nil && p.listing != err.Error() {
			p.logger.Warn("listing pending plan projections", zap.Error(err))
			p.listing = err.Error()
		}
		return
	}
	p.listing = ""
	for _, env := range pending {
		if ctx.Err() != nil {
			return
		}
		// Over the budget: again once the wait is over, or at once if
		// what it is made from changed.
		var input [2]int64
		o := p.over[env]
		if o != nil {
			desired, revision, err := p.store.ProjectionInput(ctx, env)
			input = [2]int64{desired, revision}
			if err == nil && input == o.input && p.now().Before(o.next) {
				continue
			}
			if err == nil && input != o.input {
				o.attempts = 0
			}
		} else if desired, revision, err := p.store.ProjectionInput(ctx, env); err == nil {
			input = [2]int64{desired, revision}
		}
		if _, err := p.store.Project(ctx, env); err != nil {
			if errors.Is(err, repository.ErrProjectionTooLarge) {
				p.wait(env, input, err)
				continue
			}
			delete(p.over, env)
			// Each failure once, until it changes or clears.
			if p.failed[env] != err.Error() {
				p.logger.Error("plan projection not stored", zap.String("environment", env.String()), zap.Error(err))
				p.failed[env] = err.Error()
			}
			continue
		}
		if p.over[env] != nil {
			p.logger.Info("plan projection back within its budget", zap.String("environment", env.String()))
		}
		delete(p.failed, env)
		delete(p.over, env)
		p.alert(ctx, env)
	}
}

// wait schedules the next projection of env, over its budget: the
// interval, doubled at each attempt up to MaxProjectionWait, less a
// random part.
func (p *PlanProjector) wait(env uuid.UUID, input [2]int64, err error) {
	o := p.over[env]
	if o == nil {
		o = &overBudget{}
		p.over[env] = o
	}
	o.input = input
	o.attempts++
	d := p.every << min(o.attempts-1, 30)
	if d <= 0 || d > MaxProjectionWait {
		d = MaxProjectionWait
	}
	d = p.jitter(d)
	o.next = p.now().Add(d)
	p.logger.Error("plan projection not stored: over the budget", zap.String("environment", env.String()),
		zap.Int("attempts", o.attempts), zap.Duration("next_in", d), zap.Error(err))
	p.failed[env] = err.Error()
	p.alerted[env] = "over"
}

// alert logs env's capacity when it reaches another level (see
// repository.SnapshotCapacity.Level).
func (p *PlanProjector) alert(ctx context.Context, env uuid.UUID) {
	c, err := p.store.SnapshotCapacity(ctx, env)
	if err != nil {
		return
	}
	level := c.Level()
	if p.alerted[env] == level {
		return
	}
	p.alerted[env] = level
	fields := []zap.Field{zap.String("environment", env.String()), zap.String("level", level),
		zap.Int64("stored_bytes", c.StoredBytes), zap.Int64("message_bytes", c.MessageBytes),
		zap.Int64("budget_bytes", c.BudgetBytes), zap.Int64("free_bytes", c.FreeBytes()),
		zap.String("reason", c.Reason())}
	if level == repository.CapacityOK {
		p.logger.Info("plans snapshot back under 80% of its budget", fields...)
		return
	}
	p.logger.Warn("plans snapshot near its budget", fields...)
}
