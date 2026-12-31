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
	// Protected by turn. A stream is tracked before the first send.
	recorded bool
	// Protected by turn: what a plans stream was sent and confirmed.
	plan planStream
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

// Start registers the instance: streams open on it only once it is.
func (p *Presence) Start(ctx context.Context) error { return p.register(ctx) }

func (p *Presence) register(ctx context.Context) error {
	id := uuid.New()
	if err := p.store.RegisterInstance(ctx, repository.ControlPlaneInstance{ID: id, Hostname: p.hostname,
		Version: p.version, Capabilities: Capabilities}); err != nil {
		return err
	}
	p.mu.Lock()
	p.id = id
	p.mu.Unlock()
	return nil
}

// Run renews the instance and sweeps the history until ctx ends.
func (p *Presence) Run(ctx context.Context) {
	beat, sweep := time.NewTicker(p.Every), time.NewTicker(p.SweepEvery)
	defer beat.Stop()
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-beat.C:
			p.beat(ctx)
		case <-sweep.C:
			if n, err := p.store.Sweep(ctx); err != nil {
				p.logger.Warn("removing the data plane stream history", zap.Error(err))
			} else if n > 0 {
				p.logger.Debug("data plane stream history removed", zap.Int("rows", n))
			}
		}
	}
}

func (p *Presence) beat(ctx context.Context) {
	p.mu.Lock()
	id := p.id
	ids := make([]uuid.UUID, 0, len(p.streams))
	for s := range p.streams {
		ids = append(ids, s)
	}
	p.mu.Unlock()
	alive, lost, err := p.store.Beat(ctx, id, ids)
	if err != nil {
		// Nothing is ended for it: what expires meanwhile is ended once
		// the registry answers again.
		p.logger.Warn("renewing this control plane instance", zap.Error(err))
		return
	}
	if !alive {
		p.logger.Warn("the registry no longer holds this control plane instance: ending its streams, registering anew")
		p.mu.Lock()
		for _, s := range p.streams {
			s.end()
		}
		p.mu.Unlock()
		if err := p.register(ctx); err != nil {
			p.logger.Warn("registering this control plane instance", zap.Error(err))
		}
		return
	}
	if len(lost) > 0 {
		p.logger.Info("ending streams the registry no longer holds open", zap.Int("streams", len(lost)))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range lost {
		if l := p.streams[s]; l != nil {
			l.end()
		}
	}
}

// Stop closes the instance's streams in the registry and marks it stopped.
func (p *Presence) Stop(ctx context.Context) error {
	return p.store.StopInstance(ctx, p.Instance())
}

func (p *Presence) track(id, dp, env, instance uuid.UUID, addr string) *liveStream {
	l := &liveStream{id: id, dp: dp, env: env, instance: instance, addr: addr,
		turn: make(chan struct{}, 1), gone: make(chan struct{})}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.streams[id] = l
	return l
}

func (p *Presence) untrack(id uuid.UUID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l := p.streams[id]; l != nil {
		l.end()
		delete(p.streams, id)
	}
}

func (p *Presence) lookup(id uuid.UUID) *liveStream {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.streams[id]
}

// from is the open streams of dp from addr.
func (p *Presence) from(dp uuid.UUID, addr string) []*liveStream {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*liveStream
	for _, l := range p.streams {
		if l.dp == dp && l.addr == addr {
			out = append(out, l)
		}
	}
	return out
}
