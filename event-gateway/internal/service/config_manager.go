// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"sync"
	"time"

	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/stream"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// apiSource lists the active Event APIs with their connections.
type apiSource interface {
	ListActive(ctx context.Context) ([]repository.EventApiWithConnection, error)
}

// ConfigManager loads event API configurations from the database
// and maintains an in-memory map for fast lookups.
type ConfigManager struct {
	repo         apiSource
	providerPool *stream.ProviderPool
	logger       *zap.Logger

	// Backoff of RetryUnavailable, signalled by a load that left Event
	// APIs without a provider.
	retryMin, retryMax time.Duration
	unavailable        chan struct{}

	// Serialize writers, but let probes and requests read the previous
	// snapshot while providers connect.
	updates sync.Mutex
	mu      sync.RWMutex
	bySlug  map[string]*repository.EventApiWithConnection
	byID    map[uuid.UUID]*repository.EventApiWithConnection
}

func NewConfigManager(repo apiSource, providerPool *stream.ProviderPool, logger *zap.Logger) *ConfigManager {
	return &ConfigManager{
		repo:         repo,
		providerPool: providerPool,
		logger:       logger,
		retryMin:     time.Second,
		retryMax:     30 * time.Second,
		unavailable:  make(chan struct{}, 1),
		bySlug:       make(map[string]*repository.EventApiWithConnection),
		byID:         make(map[uuid.UUID]*repository.EventApiWithConnection),
	}
}

// LoadAll reads all active event APIs from the database and populates the
// in-memory map. Connections whose settings changed get a new provider;
// the providers it replaces, and those no Event API uses, close once the
// new configuration is in place, ending their sessions.
func (cm *ConfigManager) LoadAll(ctx context.Context) error {
	return cm.Refresh(ctx, nil)
}

// Refresh is like LoadAll, but reloads the schema of each newly routable
// Event API before publishing it. This includes active APIs whose provider
// failed to open on a previous load. Startup loads all schemas separately.
func (cm *ConfigManager) Refresh(ctx context.Context, reloadSchema func(context.Context, uuid.UUID, bool)) error {
	cm.updates.Lock()
	defer cm.updates.Unlock()
	apis, err := cm.repo.ListActive(ctx)
	if err != nil {
		return err
	}

	bySlug := make(map[string]*repository.EventApiWithConnection, len(apis))
	byID := make(map[uuid.UUID]*repository.EventApiWithConnection, len(apis))
	inUse := make(map[uuid.UUID]bool)

	for i := range apis {
		api := &apis[i]
		// Readiness must count even the connections we could not open.
		byID[api.ID] = api
		inUse[api.Connection.ID] = true
		provider, err := cm.providerPool.Acquire(api.Connection)
		if err != nil {
			cm.logger.Error("failed to create stream provider for event api",
				zap.String("slug", api.Slug),
				zap.String("type", api.Connection.ConnectionType),
				zap.Error(err),
			)
			continue
		}
		api.Provider = provider
		bySlug[api.Slug] = api
	}

	if reloadSchema != nil {
		for _, api := range bySlug {
			if _, wasRoutable := cm.GetByID(api.ID); !wasRoutable {
				reloadSchema(ctx, api.ID, api.SchemaValidation)
			}
		}
	}

	cm.mu.Lock()
	cm.byID, cm.bySlug = byID, bySlug
	cm.mu.Unlock()
	cm.providerPool.Retain(inUse)

	if len(byID) > len(bySlug) {
		select {
		case cm.unavailable <- struct{}{}:
		default:
		}
	}
	cm.logger.Info("loaded event api configs", zap.Int("configured", len(byID)), zap.Int("available", len(bySlug)))
	return nil
}

// Unavailable counts the active Event APIs whose provider failed to open.
func (cm *ConfigManager) Unavailable() int {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return len(cm.byID) - len(cm.bySlug)
}

// RetryUnavailable calls refresh, with backoff, while a load leaves Event
// APIs without a provider, until ctx ends. refresh reloads the
// configuration, with LoadAll.
func (cm *ConfigManager) RetryUnavailable(ctx context.Context, refresh func(context.Context)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-cm.unavailable:
		}
		for delay := cm.retryMin; cm.Unavailable() > 0; delay = min(2*delay, cm.retryMax) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			refresh(ctx)
		}
	}
}

// GetBySlug returns the event API config for a given slug.
func (cm *ConfigManager) GetBySlug(slug string) (*repository.EventApiWithConnection, bool) {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	api, ok := cm.bySlug[slug]
	return api, ok
}

// GetByID returns the event API config for a given ID.
func (cm *ConfigManager) GetByID(id uuid.UUID) (*repository.EventApiWithConnection, bool) {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	api, ok := cm.byID[id]
	if !ok || api.Provider == nil {
		return nil, false
	}
	return api, true
}

// Count returns the number of routable event APIs.
func (cm *ConfigManager) Count() int {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return len(cm.bySlug)
}

// ListAll includes active APIs awaiting a provider, for readiness and schema loading.
func (cm *ConfigManager) ListAll() []repository.EventApiWithConnection {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	result := make([]repository.EventApiWithConnection, 0, len(cm.byID))
	for _, api := range cm.byID {
		result = append(result, *api)
	}
	return result
}

// ListWebhookEnabled returns all active Event APIs that have webhook_enabled=true.
func (cm *ConfigManager) ListWebhookEnabled() []repository.EventApiWithConnection {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	var result []repository.EventApiWithConnection
	for _, api := range cm.byID {
		if api.WebhookEnabled && api.Provider != nil {
			result = append(result, *api)
		}
	}
	return result
}
