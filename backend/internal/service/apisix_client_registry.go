// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// APISIXClientRegistry manages APISIX clients for multiple environments.
// Clients are lazily created and cached; Invalidate on environment update/delete.
type APISIXClientRegistry struct {
	mu      sync.RWMutex
	clients map[uuid.UUID]*APISIXClient
	// built is what each cached client was built from (clientKey)
	built    map[uuid.UUID]string
	envRepo  repository.EnvironmentQuerier
	fallback *APISIXClient
	logger   *zap.Logger
	store    AdminStore
	// factory builds the clients when there is no store (tests)
	factory func(model.Environment) *APISIXClient
	sealer  *sealing.Sealer
	planes  DataPlaneLister
	health  HealthSource
}

// SetStore makes every environment's client, and the fallback (the
// default environment), answer from store: the gateway configuration in
// Postgres the control plane streams.
func (r *APISIXClientRegistry) SetStore(store AdminStore) {
	r.mu.Lock()
	r.store = store
	r.clients = make(map[uuid.UUID]*APISIXClient)
	r.built = make(map[uuid.UUID]string)
	r.mu.Unlock()
	r.fallback.storeFor = func(ctx context.Context) *storeAdmin {
		env, err := r.envRepo.GetDefault(ctx)
		if err != nil || env == nil {
			return nil
		}
		r.mu.RLock()
		sealer, planes, health := r.sealer, r.planes, r.health
		r.mu.RUnlock()
		a := newStoreAdmin(store, env.ID, sealer)
		a.planes = planes
		a.health = health
		return a
	}
}

// SetDataPlanes gives environments on fuseone-gw their gateway status
// (GatewayStatus): their data planes.
func (r *APISIXClientRegistry) SetDataPlanes(p DataPlaneLister) {
	r.mu.Lock()
	r.planes = p
	r.clients = make(map[uuid.UUID]*APISIXClient)
	r.built = make(map[uuid.UUID]string)
	r.mu.Unlock()
}

// SetHealth gives environments on fuseone-gw their upstream health (the
// Control API's /v1/healthcheck): their data planes' reports.
func (r *APISIXClientRegistry) SetHealth(h HealthSource) {
	r.mu.Lock()
	r.health = h
	r.clients = make(map[uuid.UUID]*APISIXClient)
	r.built = make(map[uuid.UUID]string)
	r.mu.Unlock()
}

// SetSealer makes the clients record certificate keys, sealed (see
// APISIXClient.SetSealer).
func (r *APISIXClientRegistry) SetSealer(s *sealing.Sealer) {
	r.mu.Lock()
	r.sealer = s
	r.clients = make(map[uuid.UUID]*APISIXClient)
	r.built = make(map[uuid.UUID]string)
	r.mu.Unlock()
	r.fallback.SetSealer(s)
}

// NewAPISIXClientRegistry creates a registry. Its clients answer once
// SetStore gives them the store; until then they refuse every request.
func NewAPISIXClientRegistry(envRepo repository.EnvironmentQuerier, logger *zap.Logger) *APISIXClientRegistry {
	return &APISIXClientRegistry{
		clients:  make(map[uuid.UUID]*APISIXClient),
		built:    make(map[uuid.UUID]string),
		envRepo:  envRepo,
		fallback: &APISIXClient{logger: logger},
		logger:   logger,
	}
}

// SetClientFactory builds the environments' clients with f when there is
// no store, and fallback serves when no environment is the default. For
// tests, which stand an Admin API in (NewAPISIXClientWith).
func (r *APISIXClientRegistry) SetClientFactory(f func(model.Environment) *APISIXClient, fallback *APISIXClient) {
	r.mu.Lock()
	r.factory = f
	r.clients = make(map[uuid.UUID]*APISIXClient)
	r.built = make(map[uuid.UUID]string)
	r.mu.Unlock()
	if fallback != nil {
		r.fallback = fallback
	}
}

// Environment is the environment a request naming envID works on: envID
// itself, or the default one when envID is uuid.Nil. uuid.Nil when there is
// no default environment.
func (r *APISIXClientRegistry) Environment(ctx context.Context, envID uuid.UUID) uuid.UUID {
	if envID != uuid.Nil {
		return envID
	}
	env, err := r.envRepo.GetDefault(ctx)
	if err != nil || env == nil {
		return uuid.Nil
	}
	return env.ID
}

// GetClient returns the APISIX client for the given environment.
// If envID is uuid.Nil, the default environment is used. The environment is
// read each time, so a change saved on another instance of the API is
// followed: the cached client is kept only while it was built from what the
// environment is now (ClientFor).
func (r *APISIXClientRegistry) GetClient(ctx context.Context, envID uuid.UUID) (*APISIXClient, error) {
	if envID == uuid.Nil {
		env, err := r.envRepo.GetDefault(ctx)
		if err != nil {
			return nil, fmt.Errorf("loading the default environment: %w", err)
		}
		if env == nil {
			if r.store != nil || r.fallback.transport == nil {
				return nil, fmt.Errorf("no default environment")
			}
			return r.fallback, nil
		}
		return r.ClientFor(ctx, *env)
	}
	env, err := r.envRepo.GetByID(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("loading environment %s: %w", envID, err)
	}
	if env == nil {
		return nil, fmt.Errorf("environment %s not found", envID)
	}
	return r.ClientFor(ctx, *env)
}

// ClientFor returns the client for env as given: the cached one when it was
// built from the same engine, addresses and key, a new one otherwise (the
// environment was changed, on this instance of the API or on another).
func (r *APISIXClientRegistry) ClientFor(_ context.Context, env model.Environment) (*APISIXClient, error) {
	key := clientKey(env)
	r.mu.RLock()
	client, ok := r.clients[env.ID]
	same := ok && r.built[env.ID] == key
	r.mu.RUnlock()
	if same {
		return client, nil
	}
	return r.build(env), nil
}

// clientKey is what a client for env is built from.
func clientKey(env model.Environment) string {
	return strings.Join([]string{env.Engine, env.AdminURL, env.APIKey, env.ControlURL}, "\x00")
}

// build makes env's client and caches it.
func (r *APISIXClientRegistry) build(env model.Environment) *APISIXClient {
	envID := env.ID
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.store != nil {
		client := NewStoreAdminClient(r.store, envID, r.sealer, r.logger)
		client.store.planes = r.planes
		client.store.health = r.health
		r.clients[envID], r.built[envID] = client, clientKey(env)
		return client
	}
	// without a store: the factory's client (tests), or one that refuses
	client := &APISIXClient{logger: r.logger}
	if r.factory != nil {
		client = r.factory(env)
	}
	client.SetSealer(r.sealer)
	r.clients[envID], r.built[envID] = client, clientKey(env)
	return client
}

// Invalidate removes a cached client (call after environment update/delete).
func (r *APISIXClientRegistry) Invalidate(envID uuid.UUID) {
	r.mu.Lock()
	delete(r.clients, envID)
	delete(r.built, envID)
	r.mu.Unlock()
}

// InvalidateAll clears the entire cache.
func (r *APISIXClientRegistry) InvalidateAll() {
	r.mu.Lock()
	r.clients = make(map[uuid.UUID]*APISIXClient)
	r.built = make(map[uuid.UUID]string)
	r.mu.Unlock()
}

// Fallback returns the default environment's client (for background
// workers): it follows whichever environment is the default.
func (r *APISIXClientRegistry) Fallback() *APISIXClient {
	return r.fallback
}
