// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"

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
	apisix  *APISIXClient
	tracing *config.TracingConfig
	logger  *zap.Logger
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
	return &SystemPolicies{apisix: apisix, tracing: tracing, logger: logger}
}

// SystemPolicyEnvironments lists the environments the platform's policies
// go to.
type SystemPolicyEnvironments interface {
	List(ctx context.Context) ([]model.Environment, error)
}

// SystemPolicyClients gives an environment's Admin API client.
type SystemPolicyClients interface {
	GetClient(ctx context.Context, env uuid.UUID) (*APISIXClient, error)
}

// SetEnvironments makes the platform's policies go to every environment,
// each through its own client: a system flow on the FuseOne Gateway, a
// global rule on APISIX.
func (sp *SystemPolicies) SetEnvironments(envs SystemPolicyEnvironments, clients SystemPolicyClients) {
	sp.envs, sp.clients = envs, clients
}

// systemPlugins are the platform's policies: a request id, metrics, and
// tracing when it is on.
func (sp *SystemPolicies) systemPlugins() map[string]interface{} {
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
	if sp.tracing != nil && sp.tracing.Enabled {
		otelPlugin := map[string]interface{}{}
		if sp.tracing.SampleRate < 1.0 && sp.tracing.SampleRate > 0 {
			otelPlugin["sampler"] = map[string]interface{}{
				"name": "trace_id_ratio",
				"options": map[string]interface{}{
					"fraction": sp.tracing.SampleRate,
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
func (sp *SystemPolicies) otelMetadata() json.RawMessage {
	addr := sp.tracing.CollectorAddress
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
// environment (to the default one when no environments are set). This is
// best-effort: an environment that cannot be written is logged, and the
// others still get them.
func (sp *SystemPolicies) EnsureSystemGlobalRules(ctx context.Context) error {
	if sp.envs == nil || sp.clients == nil {
		return sp.ensureDefault(ctx)
	}
	envs, err := sp.envs.List(ctx)
	if err != nil {
		sp.logger.Warn("failed to list environments for the system policies", zap.Error(err))
		return nil // best-effort
	}
	for _, env := range envs {
		_ = sp.EnsureIn(ctx, env)
	}
	return nil
}

// EnsureIn writes the platform's policies to env: its system flow on the
// FuseOne Gateway, its global rule on APISIX, and the tracing metadata.
// Errors are logged and returned.
func (sp *SystemPolicies) EnsureIn(ctx context.Context, env model.Environment) error {
	log := sp.logger.With(zap.String("environment", env.Slug))
	if sp.clients == nil {
		return nil
	}
	client, err := sp.clients.GetClient(ctx, env.ID)
	if err == nil && client == nil {
		err = errors.New("no Admin API client")
	}
	if err == nil {
		err = sp.write(ctx, client, env.ID, env.Engine == EngineFuseoneGW && sp.flows != nil)
	}
	if err != nil {
		log.Warn("failed to ensure the system policies", zap.String("reason", adminBackupError(err)))
		return err
	}
	log.Info("system policies ensured", zap.Bool("tracing", sp.tracing != nil && sp.tracing.Enabled))
	return nil
}

// ensureDefault writes them through the default client: the environment
// gatewayEnv names, if it is on the FuseOne Gateway.
func (sp *SystemPolicies) ensureDefault(ctx context.Context) error {
	env, onGateway := sp.onGateway(ctx)
	if err := sp.write(ctx, sp.apisix, env, onGateway); err != nil {
		sp.logger.Warn("failed to ensure system global rule",
			zap.String("id", SystemGlobalRuleID),
			zap.Error(err),
		)
	}
	return nil // best-effort
}

// write writes the policies through client: as env's system flow, in the
// same revision as the removal of the rule it replaces, when flow; as the
// global rule otherwise. Then the tracing metadata, when tracing is on.
func (sp *SystemPolicies) write(ctx context.Context, client *APISIXClient, env uuid.UUID, flow bool) error {
	plugins := sp.systemPlugins()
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
	if sp.tracing != nil && sp.tracing.Enabled {
		if _, err := client.CreateWithID(ctx, "plugin_metadata", "opentelemetry", sp.otelMetadata()); err != nil {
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

// UpdateTracing updates the tracing configuration at runtime.
// It modifies the in-memory config, pushes the new settings to APISIX,
// and persists to the settings store via the caller.
func (sp *SystemPolicies) UpdateTracing(ctx context.Context, enabled bool, sampleRate float64, retentionDays int) error {
	sp.tracing.Enabled = enabled
	sp.tracing.SampleRate = sampleRate
	if retentionDays > 0 {
		sp.tracing.RetentionDays = retentionDays
	}

	// Re-apply the full global rule (includes toggling opentelemetry on/off)
	return sp.EnsureSystemGlobalRules(ctx)
}
