// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"sync"

	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/stream"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

// ConfigManager loads event API configurations from the database
// and maintains an in-memory map for fast lookups.
type ConfigManager struct {
	repo         *repository.EventApiRepository
	providerPool *stream.ProviderPool
	logger       *zap.Logger

	// Serialize writers, but let probes and requests read the previous
	// snapshot while providers connect.
	updates sync.Mutex
	mu      sync.RWMutex
	bySlug  map[string]*repository.EventApiWithConnection
	byID    map[uuid.UUID]*repository.EventApiWithConnection
}

func NewConfigManager(repo *repository.EventApiRepository, providerPool *stream.ProviderPool, logger *zap.Logger) *ConfigManager {
	return &ConfigManager{
		repo:         repo,
		providerPool: providerPool,
		logger:       logger,
		bySlug:       make(map[string]*repository.EventApiWithConnection),
		byID:         make(map[uuid.UUID]*repository.EventApiWithConnection),
	}
}

// LoadAll reads all active event APIs from the database and populates the in-memory map.
func (cm *ConfigManager) LoadAll(ctx context.Context) error {
	cm.updates.Lock()
	defer cm.updates.Unlock()
	apis, err := cm.repo.ListActive(ctx)
	if err != nil {
		return err
	}

	bySlug := make(map[string]*repository.EventApiWithConnection, len(apis))
	byID := make(map[uuid.UUID]*repository.EventApiWithConnection, len(apis))

	for i := range apis {
		api := &apis[i]
		// Readiness must count even the connections we could not open.
		byID[api.ID] = api
		provider, err := cm.providerPool.GetOrCreate(api.Connection)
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

	cm.mu.Lock()
	cm.byID, cm.bySlug = byID, bySlug
	cm.mu.Unlock()
	cm.logger.Info("loaded event api configs", zap.Int("configured", len(byID)), zap.Int("available", len(bySlug)))
	return nil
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

// OnConfigChanged handles PostgreSQL NOTIFY for event_api_config_changed.
// It reloads the specific event API from the database.
func (cm *ConfigManager) OnConfigChanged(payload string) {
	id, err := uuid.Parse(payload)
	if err != nil {
		cm.logger.Warn("invalid config change payload", zap.String("payload", payload))
		// Full reload as fallback
		if err := cm.LoadAll(context.Background()); err != nil {
			cm.logger.Error("full reload failed", zap.Error(err))
		}
		return
	}

	cm.updates.Lock()
	defer cm.updates.Unlock()
	api, err := cm.repo.GetByID(context.Background(), id)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			cm.logger.Error("reload event api", zap.Error(err))
			return
		}
		// Deleted, unpublished or its connection is disabled.
		cm.mu.Lock()
		for slug, existing := range cm.bySlug {
			if existing.ID == id {
				delete(cm.bySlug, slug)
				break
			}
		}
		delete(cm.byID, id)
		cm.mu.Unlock()
		cm.logger.Info("event api removed from config", zap.String("id", id.String()))
		return
	}

	provider, err := cm.providerPool.GetOrCreate(api.Connection)
	if err != nil {
		cm.logger.Error("failed to create stream provider on config change", zap.Error(err))
	} else {
		api.Provider = provider
	}

	cm.mu.Lock()
	// Remove old slug mapping if slug changed
	for slug, existing := range cm.bySlug {
		if existing.ID == id {
			delete(cm.bySlug, slug)
			break
		}
	}
	if api.Provider != nil {
		cm.bySlug[api.Slug] = api
	}
	cm.byID[api.ID] = api
	cm.mu.Unlock()

	cm.logger.Info("event api config updated",
		zap.String("slug", api.Slug),
		zap.String("status", api.Status),
	)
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
