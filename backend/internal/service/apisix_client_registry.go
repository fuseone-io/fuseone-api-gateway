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

	"github.com/fuseone/api-gateway/internal/config"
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
	recorder ConfigRecorder
	sealer   *sealing.Sealer
	planes   DataPlaneLister
	health   HealthSource
}

// SetRecorder makes the clients record the gateway resources they write (see
// APISIXClient.SetRecorder): each environment's client under its own
// environment, the config.yaml fallback under the default environment.
func (r *APISIXClientRegistry) SetRecorder(rec ConfigRecorder) {
	r.mu.Lock()
	r.recorder = rec
	r.clients = make(map[uuid.UUID]*APISIXClient)
	r.built = make(map[uuid.UUID]string)
	r.mu.Unlock()
	r.fallback.SetRecorder(rec, func(ctx context.Context) (uuid.UUID, bool) {
		env, err := r.envRepo.GetDefault(ctx)
		if err != nil || env == nil {
			return uuid.Nil, false
		}
		return env.ID, true
	})
	// The fallback writes the default environment: to Postgres alone when
	// it is on fuseone-gw.
	r.fallback.storeFor = func(ctx context.Context) *storeAdmin {
		store, ok := rec.(AdminStore)
		if !ok {
			return nil
		}
		env, err := r.envRepo.GetDefault(ctx)
		if err != nil || env == nil || env.Engine != EngineFuseoneGW {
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

// NewAPISIXClientRegistry creates a registry with a fallback client from config.yaml.
func NewAPISIXClientRegistry(envRepo repository.EnvironmentQuerier, fallbackCfg *config.APISIXConfig, logger *zap.Logger) *APISIXClientRegistry {
	return &APISIXClientRegistry{
		clients:  make(map[uuid.UUID]*APISIXClient),
		built:    make(map[uuid.UUID]string),
		envRepo:  envRepo,
		fallback: NewAPISIXClient(fallbackCfg, logger),
		logger:   logger,
	}
}

// Environment is the environment a request naming envID works on: envID
// itself, or the default one when envID is uuid.Nil. uuid.Nil when there is
// no default environment (the client configured in the config file serves).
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
// read each time, so a change saved on another instance of the API (engine,
// addresses, key) is followed: the cached client is kept only while it was
// built from what the environment is now (ClientFor).
func (r *APISIXClientRegistry) GetClient(ctx context.Context, envID uuid.UUID) (*APISIXClient, error) {
	if envID = r.Environment(ctx, envID); envID == uuid.Nil {
		// Fall back to config-based client
		return r.fallback, nil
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
	if store, ok := r.recorder.(AdminStore); ok && env.Engine == EngineFuseoneGW {
		client := NewStoreAdminClient(store, envID, r.sealer, r.logger)
		client.store.planes = r.planes
		client.store.health = r.health
		r.clients[envID], r.built[envID] = client, clientKey(env)
		return client
	}
	cfg := &config.APISIXConfig{
		AdminURL:   env.AdminURL,
		APIKey:     env.APIKey,
		ControlURL: env.ControlURL,
	}
	client := NewAPISIXClient(cfg, r.logger)
	if r.recorder != nil {
		id := envID
		client.SetRecorder(r.recorder, func(context.Context) (uuid.UUID, bool) { return id, true })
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

// Fallback returns the config.yaml-based client (for background workers).
func (r *APISIXClientRegistry) Fallback() *APISIXClient {
	return r.fallback
}
