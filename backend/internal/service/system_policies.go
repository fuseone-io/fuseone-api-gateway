// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// SystemGlobalRuleID is the fixed ID for the platform-managed global rule.
const SystemGlobalRuleID = "fuseone_platform"

// SystemPolicies manages platform-level global rules that are auto-created
// on startup and shown as read-only in the frontend.
type SystemPolicies struct {
	apisix *APISIXClient
	logger *zap.Logger
	// tracing is the configuration in force: the config file's, then the
	// persisted setting when store is set. Read it with Tracing or current.
	mu      sync.RWMutex
	tracing config.TracingConfig
	store   TracingStore
	// envLocks keeps the writes to one environment in order
	envLocks sync.Map // uuid.UUID -> *sync.Mutex
	// flows keeps the platform's policies as its system flow when the
	// environment (gatewayEnv) is served by the FuseOne Gateway.
	flows      FlowBatcher
	gatewayEnv func(context.Context) (uuid.UUID, bool)
	// envs and clients, when set: every environment gets the policies
	envs    SystemPolicyEnvironments
	clients SystemPolicyClients
}

// SetFlowStore makes the platform's policies a platform flow, not a global
// rule, when gatewayEnv names an environment on the FuseOne Gateway.
func (sp *SystemPolicies) SetFlowStore(flows FlowBatcher, gatewayEnv func(context.Context) (uuid.UUID, bool)) {
	sp.flows, sp.gatewayEnv = flows, gatewayEnv
}

func NewSystemPolicies(apisix *APISIXClient, tracing *config.TracingConfig, logger *zap.Logger) *SystemPolicies {
	sp := &SystemPolicies{apisix: apisix, logger: logger}
	if tracing != nil {
		sp.tracing = *tracing
	}
	return sp
}

// TracingStore keeps the tracing setting the console saves (key "tracing").
type TracingStore interface {
	Get(ctx context.Context, key string) (json.RawMessage, error)
}

// SetTracingStore makes the persisted tracing setting the one in force:
// every write of the policies reads it first, so an instance whose memory
// is behind (another replica changed it) does not write the old one back.
func (sp *SystemPolicies) SetTracingStore(store TracingStore) {
	sp.mu.Lock()
	sp.store = store
	sp.mu.Unlock()
}

// Current is the tracing configuration this instance last knew, without
// reading the store.
func (sp *SystemPolicies) Current() config.TracingConfig {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	return sp.tracing
}

// Tracing is the tracing configuration in force: the persisted setting,
// when there is a store, over the config file's. This instance's memory
// follows it.
func (sp *SystemPolicies) Tracing(ctx context.Context) (config.TracingConfig, error) {
	sp.mu.RLock()
	store, t := sp.store, sp.tracing
	sp.mu.RUnlock()
	if store == nil {
		return t, nil
	}
	raw, err := store.Get(ctx, "tracing")
	if err != nil {
		return t, err
	}
	if raw == nil {
		return t, nil
	}
	var saved struct {
		Enabled       *bool    `json:"enabled"`
		SampleRate    *float64 `json:"sample_rate"`
		RetentionDays *int     `json:"retention_days"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		return t, err
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if saved.Enabled != nil {
		sp.tracing.Enabled = *saved.Enabled
	}
	if saved.SampleRate != nil {
		sp.tracing.SampleRate = *saved.SampleRate
	}
	if saved.RetentionDays != nil && *saved.RetentionDays > 0 {
		sp.tracing.RetentionDays = *saved.RetentionDays
	}
	return sp.tracing, nil
}

// Reload makes this instance's memory follow the persisted setting (for the
// settings listener: another replica changed it).
func (sp *SystemPolicies) Reload(ctx context.Context) {
	if _, err := sp.Tracing(ctx); err != nil {
		sp.logger.Warn("failed to read the tracing setting", zap.Error(err))
	}
}

func (sp *SystemPolicies) lockEnv(env uuid.UUID) func() {
	m, _ := sp.envLocks.LoadOrStore(env, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// SystemPolicyEnvironments lists the environments the platform's policies
// go to.
type SystemPolicyEnvironments interface {
	List(ctx context.Context) ([]model.Environment, error)
	GetByID(ctx context.Context, id uuid.UUID) (*model.Environment, error)
}

// SystemPolicyClients gives the Admin API client for an environment as it
// is now (not one cached for an earlier engine or address).
type SystemPolicyClients interface {
	ClientFor(ctx context.Context, env model.Environment) (*APISIXClient, error)
}

// SetEnvironments makes the platform's policies go to every environment,
// each through its own client: a system flow on the FuseOne Gateway, a
// global rule on APISIX.
func (sp *SystemPolicies) SetEnvironments(envs SystemPolicyEnvironments, clients SystemPolicyClients) {
	sp.envs, sp.clients = envs, clients
}

// systemPlugins are the platform's policies: a request id, metrics, and
// tracing when it is on.
func systemPlugins(tracing config.TracingConfig) map[string]interface{} {
	// Note: APISIX global_rules do NOT support labels (unlike routes/services).
	// We identify system rules by their well-known ID (fuseone_platform) instead.
	plugins := map[string]interface{}{
		"request-id": map[string]interface{}{
			"header_name":         "X-Correlation-Id",
			"include_in_response": true,
			"algorithm":           "uuid",
		},
		"prometheus": map[string]interface{}{
			"prefer_name": true,
		},
	}

	// Auto-enable opentelemetry tracing for all routes (Sensedia-style).
	// Users don't need to add anything to their flows — tracing is automatic.
	// IMPORTANT: APISIX opentelemetry plugin defaults to sampler=always_off,
	// so we MUST explicitly set the sampler or no spans will be created.
	if tracing.Enabled {
		otelPlugin := map[string]interface{}{}
		if tracing.SampleRate < 1.0 && tracing.SampleRate > 0 {
			otelPlugin["sampler"] = map[string]interface{}{
				"name": "trace_id_ratio",
				"options": map[string]interface{}{
					"fraction": tracing.SampleRate,
				},
			}
		} else {
			// SampleRate >= 1.0 means trace everything
			otelPlugin["sampler"] = map[string]interface{}{
				"name": "always_on",
				"options": map[string]interface{}{
					"fraction": 1,
				},
			}
		}
		// Include nginx timing variables as span attributes so the backend
		// can decompose the root span into a meaningful waterfall (gateway
		// vs upstream breakdown) without any custom APISIX plugin.
		otelPlugin["additional_attributes"] = []string{
			"upstream_response_time",
			"upstream_connect_time",
			"upstream_header_time",
			"upstream_addr",
			"upstream_status",
		}
		plugins["opentelemetry"] = otelPlugin

		// Enable fuseone-timing globally — provides per-phase timing attributes
		// (rewrite_ms, access_plus_upstream_ms, header_filter_ms) that the backend
		// uses to decompose "Gateway Processing" into meaningful waterfall sub-spans.
		plugins["fuseone-timing"] = map[string]interface{}{}
	}
	return plugins
}

// otelMetadata is the opentelemetry plugin's metadata: where the traces go.
func otelMetadata(tracing config.TracingConfig) json.RawMessage {
	addr := tracing.CollectorAddress
	if addr == "" {
		addr = "host.docker.internal:8080"
	}
	otelMeta := map[string]interface{}{
		"resource": map[string]interface{}{
			"service.name": "fuseone-gateway",
		},
		"collector": map[string]interface{}{
			"address":         addr,
			"request_timeout": 3,
			"request_headers": map[string]interface{}{
				"Content-Type": "application/x-protobuf",
			},
		},
		"batch_span_processor": map[string]interface{}{
			"max_export_batch_size": 64,
			"inactive_timeout":      2,
		},
		"trace_id_source": "x-request-id",
		"set_ngx_var":     true,
	}
	data, _ := json.Marshal(otelMeta)
	return data
}

// EnsureSystemGlobalRules writes the platform's policies to every
// environment (to the default one when there are none). This is
// best-effort: an environment that cannot be written is logged, and the
// others still get them.
func (sp *SystemPolicies) EnsureSystemGlobalRules(ctx context.Context) error {
	if sp.envs == nil || sp.clients == nil {
		return sp.ensureDefault(ctx)
	}
	envs, err := sp.envs.List(ctx)
	if err != nil {
		// not knowing the environments, the default client may be the
		// wrong one: write none
		sp.logger.Warn("failed to list environments for the system policies", zap.Error(err))
		return nil // best-effort
	}
	if len(envs) == 0 {
		return sp.ensureDefault(ctx)
	}
	for _, env := range envs {
		_ = sp.EnsureIn(ctx, env)
	}
	return nil
}

// ensureAttempts bounds the rewrites of an environment whose tracing
// setting changed while it was written.
const ensureAttempts = 3

// EnsureIn writes the platform's policies to env, as it is now in the
// environments store: its system flow on the FuseOne Gateway, its global
// rule on APISIX, and the tracing metadata. The writes to one environment
// go in order, each with the tracing setting in force; a write that saw the
// setting change underneath is done again. Errors are logged and returned.
func (sp *SystemPolicies) EnsureIn(ctx context.Context, env model.Environment) error {
	log := sp.logger.With(zap.String("environment", env.Slug))
	if sp.clients == nil {
		return nil
	}
	defer sp.lockEnv(env.ID)()
	err := sp.ensureIn(ctx, &env)
	if err != nil {
		log.Warn("failed to ensure the system policies", zap.String("reason", adminBackupError(err)))
		return err
	}
	return nil
}

var errNoAdminClient = errors.New("no Admin API client")

func (sp *SystemPolicies) ensureIn(ctx context.Context, env *model.Environment) error {
	if sp.envs != nil {
		// the engine and address in force, not the ones the caller saw
		now, err := sp.envs.GetByID(ctx, env.ID)
		if err != nil {
			return err
		}
		if now == nil {
			return nil // deleted meanwhile
		}
		env = now
	}
	client, err := sp.clients.ClientFor(ctx, *env)
	if err == nil && client == nil {
		err = errNoAdminClient
	}
	if err != nil {
		return err
	}
	tracing, err := sp.Tracing(ctx)
	if err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		flow := env.Engine == EngineFuseoneGW && sp.flows != nil
		if err := sp.write(ctx, client, env.ID, flow, tracing); err != nil {
			return err
		}
		// the setting, or the environment (another instance switched its
		// engine or address), may have changed while this wrote
		now, err := sp.Tracing(ctx)
		if err != nil {
			return err
		}
		moved := false
		if sp.envs != nil {
			current, err := sp.envs.GetByID(ctx, env.ID)
			if err != nil {
				return err
			}
			if current == nil {
				return nil // deleted meanwhile
			}
			if moved = clientKey(*current) != clientKey(*env); moved {
				env = current
				if client, err = sp.clients.ClientFor(ctx, *env); err == nil && client == nil {
					err = errNoAdminClient
				}
				if err != nil {
					return err
				}
			}
		}
		if now == tracing && !moved {
			break
		}
		if attempt == ensureAttempts {
			return errors.New("the tracing setting or the environment kept changing")
		}
		tracing = now
	}
	sp.logger.Info("system policies ensured", zap.String("environment", env.Slug), zap.Bool("tracing", tracing.Enabled))
	return nil
}

// ensureDefault writes them through the default client: the environment
// gatewayEnv names, if it is on the FuseOne Gateway.
func (sp *SystemPolicies) ensureDefault(ctx context.Context) error {
	env, onGateway := sp.onGateway(ctx)
	defer sp.lockEnv(env)()
	tracing, err := sp.Tracing(ctx)
	if err == nil {
		err = sp.write(ctx, sp.apisix, env, onGateway, tracing)
	}
	if err != nil {
		sp.logger.Warn("failed to ensure system global rule",
			zap.String("id", SystemGlobalRuleID),
			zap.Error(err),
		)
	}
	return nil // best-effort
}

// write writes the policies, with tracing as given, through client: as
// env's system flow, in the same revision as the removal of the rule it
// replaces, when flow; as the global rule otherwise. Then the tracing
// metadata, when tracing is on.
func (sp *SystemPolicies) write(ctx context.Context, client *APISIXClient, env uuid.UUID, flow bool, tracing config.TracingConfig) error {
	plugins := systemPlugins(tracing)
	var err error
	if flow {
		_, err = sp.flows.Batch(ctx, env, func(r repository.BatchReader) ([]repository.Write, error) {
			if err := checkFlowTarget(r, SystemGlobalRuleID, false); err != nil {
				return nil, err
			}
			return []repository.Write{
				{Kind: "platform_flows", ID: SystemFlowID, Value: SystemFlow(plugins)},
				{Kind: "global_rules", ID: SystemGlobalRuleID, Delete: true},
			}, nil
		})
	} else {
		data, _ := json.Marshal(map[string]interface{}{"plugins": plugins})
		_, err = client.CreateWithID(ctx, "global_rules", SystemGlobalRuleID, data)
	}
	if err != nil {
		return err
	}
	// Without the opentelemetry metadata the plugin warns and sends nothing.
	if tracing.Enabled {
		if _, err := client.CreateWithID(ctx, "plugin_metadata", "opentelemetry", otelMetadata(tracing)); err != nil {
			return err
		}
	}
	return nil
}

func (sp *SystemPolicies) onGateway(ctx context.Context) (uuid.UUID, bool) {
	if sp.flows == nil || sp.gatewayEnv == nil {
		return uuid.Nil, false
	}
	return sp.gatewayEnv(ctx)
}

// UpdateTracing sets the tracing configuration at runtime and writes the
// policies with it to every environment. With a tracing store, the caller
// persists the setting first: the writes read it from there.
func (sp *SystemPolicies) UpdateTracing(ctx context.Context, enabled bool, sampleRate float64, retentionDays int) error {
	sp.mu.Lock()
	sp.tracing.Enabled = enabled
	sp.tracing.SampleRate = sampleRate
	if retentionDays > 0 {
		sp.tracing.RetentionDays = retentionDays
	}
	sp.mu.Unlock()

	// Re-apply the full global rule (includes toggling opentelemetry on/off)
	return sp.EnsureSystemGlobalRules(ctx)
}
