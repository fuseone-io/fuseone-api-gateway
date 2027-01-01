// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

// DefaultVariantFreshness is how old a shared plans variant may be when a
// stream takes it after its read ended: a lease renewal rests on a full
// read begun no longer ago, or on one the stream waited for.
const DefaultVariantFreshness = 5 * time.Second

// SharedPlans reads each environment's plans variant from src once for
// all the streams of this control plane that need it together: the
// streams of an environment notified of a change, and those whose
// renewal falls within fresh of the last full read.
//
// A variant is shared only with a stream whose own lease state, read just
// before, names the same revision, generations, generation row and
// projection state as the variant's read; that stream gets the variant
// with its own state, so a lease runs from that read. Every stream still
// confirms its lease on its own. A failed read is not kept.
func SharedPlans(src PlanSource, fresh time.Duration) PlanSource {
	return &sharedPlans{src: src, fresh: fresh, now: time.Now, envs: map[uuid.UUID]*sharedVariant{}}
}

type sharedPlans struct {
	src   PlanSource
	fresh time.Duration
	now   func() time.Time
	mu    sync.Mutex
	envs  map[uuid.UUID]*sharedVariant
}

// sharedVariant is an environment's last variant read, or the one being
// read (done open).
type sharedVariant struct {
	done   chan struct{}
	key    variantKey
	v      repository.PlanVariant
	err    error
	readAt time.Time
}

// variantKey is what a variant's bytes follow, in its lease state.
type variantKey struct {
	hasRevision, hasGeneration, needsProjection bool
	revision, desired, materialized             int64
	incarnation                                 uuid.UUID
}

func keyOf(s repository.LeaseState) variantKey {
	return variantKey{hasRevision: s.HasRevision, hasGeneration: s.HasGeneration, needsProjection: s.NeedsProjection,
		revision: s.ConfigRevision, desired: s.Desired, materialized: s.Materialized, incarnation: s.Incarnation}
}

func (p *sharedPlans) PlanVariant(ctx context.Context, env uuid.UUID) (repository.PlanVariant, error) {
	st, err := p.src.LeaseState(ctx, env)
	if err != nil {
		return repository.PlanVariant{}, err
	}
	want := keyOf(st)
	for {
		p.mu.Lock()
		e := p.envs[env]
		if e == nil {
			break
		}
		select {
		case <-e.done:
			if e.err == nil && e.key == want && p.now().Sub(e.readAt) < p.fresh {
				p.mu.Unlock()
				v := e.v
				v.State = st
				return v, nil
			}
		default:
			// A read in flight: wait for it. Its result is this
			// stream's too, however long it took, when it serves the
			// state this stream read; so is its failure, unless the
			// stream that read gave up.
			p.mu.Unlock()
			select {
			case <-e.done:
				if e.err == nil && e.key == want {
					v := e.v
					v.State = st
					return v, nil
				}
				if e.err != nil && !givenUp(e.err) {
					return repository.PlanVariant{}, e.err
				}
				continue
			case <-ctx.Done():
				return repository.PlanVariant{}, ctx.Err()
			}
		}
		break
	}
	// This stream reads, for itself and those that come meanwhile.
	e := &sharedVariant{done: make(chan struct{}), readAt: p.now()}
	p.envs[env] = e
	p.mu.Unlock()
	e.v, e.err = p.src.PlanVariant(ctx, env)
	if e.err == nil {
		e.key = keyOf(e.v.State)
	}
	close(e.done)
	if e.err != nil {
		p.mu.Lock()
		if p.envs[env] == e {
			delete(p.envs, env)
		}
		p.mu.Unlock()
	}
	return e.v, e.err
}

// givenUp tells a read that ended with the context of the stream that
// made it.
func givenUp(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (p *sharedPlans) LeaseState(ctx context.Context, env uuid.UUID) (repository.LeaseState, error) {
	return p.src.LeaseState(ctx, env)
}
