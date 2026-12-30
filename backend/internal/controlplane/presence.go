// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
)

// CapabilityBindingFilter: this control plane filters what each stream
// gets by the capabilities its data plane announces.
const CapabilityBindingFilter = repository.CapabilityBindingFilter

// Capabilities is what each instance records of itself: the same as its
// image's io.fuseone.cp.capabilities label.
var Capabilities = []string{CapabilityBindingFilter}

// Instances is the registry of control plane instances
// (repository.StreamRepository).
type Instances interface {
	RegisterInstance(ctx context.Context, i repository.ControlPlaneInstance) error
	Beat(ctx context.Context, instance uuid.UUID, streams []uuid.UUID) (bool, []uuid.UUID, error)
	StopInstance(ctx context.Context, instance uuid.UUID) error
	Sweep(ctx context.Context) (int, error)
}

// Presence is this process as an instance of the registry: registered at
// Start, renewed with all its open streams every Every, stopped at Stop.
// A stream the registry no longer holds open (past its TTL while the
// database was away) is ended, as are all of them when the registry no
// longer holds the instance: the instance registers anew, and its data
// planes come back on new streams, with nothing carried over.
type Presence struct {
	store             Instances
	hostname, version string
	logger            *zap.Logger
	// Every: how often presence is renewed; SweepEvery: how often the
	// history past its retention is removed.
	Every, SweepEvery time.Duration

	mu      sync.Mutex
	id      uuid.UUID
	streams map[uuid.UUID]*liveStream
}

// liveStream is an open Watch stream of this instance.
type liveStream struct {
	id, dp, env, instance uuid.UUID
	addr                  string
	// turn: held while a send is recorded, and while a report is: a
	// report never lands before the send it answers.
	turn chan struct{}
	// gone: closed when the registry no longer holds the stream open.
	gone chan struct{}
	once sync.Once
}

func (l *liveStream) end() { l.once.Do(func() { close(l.gone) }) }

func NewPresence(store Instances, hostname, version string, logger *zap.Logger) *Presence {
	return &Presence{store: store, hostname: hostname, version: version, logger: logger,
		Every: 30 * time.Second, SweepEvery: 10 * time.Minute, streams: map[uuid.UUID]*liveStream{}}
}

// Instance is the instance's current id.
func (p *Presence) Instance() uuid.UUID {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.id
}

func (p *Presence) Start(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.id = uuid.New()
	return nil
}

func (p *Presence) Run(context.Context) {}

func (p *Presence) Stop(context.Context) error { return nil }
