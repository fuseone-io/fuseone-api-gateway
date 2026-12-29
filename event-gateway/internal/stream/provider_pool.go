// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"fmt"
	"reflect"
	"sync"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Settings tune the providers the pool opens.
type Settings struct {
	Kafka KafkaSettings
}

// ProviderPool holds one provider, and one broker client, per connection,
// opened with the connection's current settings. A reload acquires the
// provider of each connection in use, then calls Retain: providers whose
// connection was edited, or that no Event API uses, close there, which
// ends their sessions.
type ProviderPool struct {
	settings Settings
	logger   *zap.Logger
	// open is newProvider, or a fake in tests.
	open func(model.StreamConnection, Settings, *zap.Logger) (StreamProvider, error)

	mu        sync.Mutex
	providers map[uuid.UUID]pooledProvider
	// retired were replaced by Acquire: they close at the next Retain,
	// once the configuration that used them is gone.
	retired []StreamProvider
}

type pooledProvider struct {
	conn     model.StreamConnection
	provider StreamProvider
}

func NewProviderPool(settings Settings, logger *zap.Logger) *ProviderPool {
	return &ProviderPool{
		settings:  settings,
		logger:    logger,
		open:      newProvider,
		providers: make(map[uuid.UUID]pooledProvider),
	}
}

func newProvider(conn model.StreamConnection, settings Settings, logger *zap.Logger) (StreamProvider, error) {
	if conn.ConnectionType == "nats" {
		return newNATSProvider(conn, logger)
	}
	return newKafkaProvider(conn, settings.Kafka, logger)
}

// Acquire returns the provider for conn: the open one when the connection's
// settings are unchanged, or else a new one. A provider it replaces, even
// when the new one fails to open, closes at the next Retain. A connection
// whose credentials could not be opened (SealErr) gets no provider.
func (p *ProviderPool) Acquire(conn model.StreamConnection) (StreamProvider, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if cur, ok := p.providers[conn.ID]; ok {
		if reflect.DeepEqual(cur.conn, conn) {
			return cur.provider, nil
		}
		delete(p.providers, conn.ID)
		p.retired = append(p.retired, cur.provider)
		p.logger.Info("stream connection changed: replacing its provider",
			zap.String("connection_id", conn.ID.String()))
	}
	if conn.SealErr != nil {
		return nil, fmt.Errorf("open %s credentials: %w", conn.ConnectionType, conn.SealErr)
	}

	prov, err := p.open(conn, p.settings, p.logger)
	if err != nil {
		return nil, fmt.Errorf("create %s provider: %w", conn.ConnectionType, err)
	}
	p.providers[conn.ID] = pooledProvider{conn: conn, provider: prov}
	p.logger.Info("stream provider created",
		zap.String("type", prov.Type()),
		zap.String("connection_id", conn.ID.String()),
	)
	return prov, nil
}

// Retain closes the providers Acquire replaced and those of connections
// not in inUse.
func (p *ProviderPool) Retain(inUse map[uuid.UUID]bool) {
	p.mu.Lock()
	closing := p.retired
	p.retired = nil
	for id, cur := range p.providers {
		if !inUse[id] {
			closing = append(closing, cur.provider)
			delete(p.providers, id)
		}
	}
	p.mu.Unlock()

	// Closing waits on the brokers: not under the lock.
	for _, prov := range closing {
		_ = prov.Close()
	}
	if len(closing) > 0 {
		p.logger.Info("stream providers closed", zap.Int("count", len(closing)))
	}
}

// Close shuts down all providers.
func (p *ProviderPool) Close() {
	p.mu.Lock()
	closing := p.retired
	p.retired = nil
	for _, cur := range p.providers {
		closing = append(closing, cur.provider)
	}
	p.providers = make(map[uuid.UUID]pooledProvider)
	p.mu.Unlock()

	for _, prov := range closing {
		_ = prov.Close()
	}
}
