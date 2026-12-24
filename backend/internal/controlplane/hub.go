// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package controlplane streams each environment's gateway configuration from
// Postgres to the fuseone-gw data planes of that environment, over gRPC.
package controlplane

import (
	"context"
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

// Snapshots reads an environment's configuration.
type Snapshots interface {
	// SnapshotSince reads it when its revision is past `known` (-1:
	// always); otherwise changed is false and nothing is built.
	SnapshotSince(ctx context.Context, env uuid.UUID, known int64) (snap repository.ConfigSnapshot, changed bool, err error)
}

// Hub keeps the latest snapshot of each environment that has subscribers and
// hands newer revisions to them. A snapshot is read once per change, however
// many data planes watch the environment.
type Hub struct {
	src  Snapshots
	mu   sync.Mutex
	envs map[uuid.UUID]*envState
}

type envState struct {
	snap repository.ConfigSnapshot
	subs map[*Sub]struct{}
}

// Sub is one data plane's subscription.
type Sub struct {
	env     uuid.UUID
	serial  string
	updates chan repository.ConfigSnapshot
	kicked  chan struct{}
	once    sync.Once
}

// Updates delivers newer snapshots. It holds one at most: a data plane that
// falls behind gets the latest, never a backlog.
func (s *Sub) Updates() <-chan repository.ConfigSnapshot { return s.updates }

// Kicked is closed when the subscription's certificate was revoked.
func (s *Sub) Kicked() <-chan struct{} { return s.kicked }

func (s *Sub) deliver(snap repository.ConfigSnapshot) {
	select {
	case <-s.updates: // drop the one not taken yet
	default:
	}
	s.updates <- snap
}

func NewHub(src Snapshots) *Hub {
	return &Hub{src: src, envs: map[uuid.UUID]*envState{}}
}

// Subscribe registers a data plane (by certificate serial) on env and
// returns the environment's current snapshot.
func (h *Hub) Subscribe(ctx context.Context, env uuid.UUID, serial string) (*Sub, repository.ConfigSnapshot, error) {
	sub := &Sub{env: env, serial: serial,
		updates: make(chan repository.ConfigSnapshot, 1), kicked: make(chan struct{})}
	// The lookup and the registration happen under one lock: otherwise the
	// environment's last subscriber could leave in between, taking the
	// environment out of the hub, and this one would never hear of a change.
	h.mu.Lock()
	if st, ok := h.envs[env]; ok {
		st.subs[sub] = struct{}{}
		snap := st.snap
		h.mu.Unlock()
		return sub, snap, nil
	}
	h.mu.Unlock()

	// A new environment: its snapshot is read without the lock.
	snap, _, err := h.src.SnapshotSince(ctx, env, -1)
	if err != nil {
		return nil, repository.ConfigSnapshot{}, err
	}
	h.mu.Lock()
	st, ok := h.envs[env]
	if !ok {
		st = &envState{snap: snap, subs: map[*Sub]struct{}{}}
		h.envs[env] = st
	}
	st.subs[sub] = struct{}{}
	snap = st.snap
	h.mu.Unlock()
	if !ok {
		// A change notified while the snapshot was read found the
		// environment unwatched and was dropped: read it once more, so the
		// subscriber does not wait for the next reconciliation.
		_ = h.Changed(ctx, env)
	}
	return sub, snap, nil
}

// Unsubscribe removes a subscription; an environment without subscribers is
// forgotten.
func (h *Hub) Unsubscribe(s *Sub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if st, ok := h.envs[s.env]; ok {
		delete(st.subs, s)
		if len(st.subs) == 0 {
			delete(h.envs, s.env)
		}
	}
}

// Changed reloads env's snapshot and hands it to the subscribers if it is
// newer than the one they have. When it is not, only its revision is read.
func (h *Hub) Changed(ctx context.Context, env uuid.UUID) error {
	h.mu.Lock()
	st, watched := h.envs[env]
	var known int64
	if watched {
		known = st.snap.Revision
	}
	h.mu.Unlock()
	if !watched {
		return nil
	}
	snap, changed, err := h.src.SnapshotSince(ctx, env, known)
	if err != nil || !changed {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.envs[env]
	// another Changed may have handed a newer one meanwhile
	if !ok || snap.Revision <= st.snap.Revision {
		return nil
	}
	st.snap = snap
	for sub := range st.subs {
		sub.deliver(snap)
	}
	return nil
}

// RefreshAll reloads every watched environment, for changes whose
// notification was missed (listener reconnecting, periodic check).
func (h *Hub) RefreshAll(ctx context.Context) {
	h.mu.Lock()
	envs := make([]uuid.UUID, 0, len(h.envs))
	for env := range h.envs {
		envs = append(envs, env)
	}
	h.mu.Unlock()
	for _, env := range envs {
		_ = h.Changed(ctx, env)
	}
}

// Kick ends the subscriptions of the given certificate serials (revoked).
func (h *Hub) Kick(serials []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, st := range h.envs {
		for sub := range st.subs {
			if slices.Contains(serials, sub.serial) {
				sub.once.Do(func() { close(sub.kicked) })
			}
		}
	}
}
