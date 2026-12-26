// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/google/uuid"
)

type ApiDefinitionService struct {
	repo           *repository.ApiDefinitionRepository
	deployRepo     *repository.ApiDeploymentRepository
	registry       *APISIXClientRegistry
	secretResolver *SecretResolver
	logger         *zap.Logger
	// deployed runs after a deployment is recorded
	deployed func(ctx context.Context, api uuid.UUID)
}

// OnDeployed hands f each API once a deployment of it is recorded (its
// subscribers' plans follow it to the environment).
func (s *ApiDefinitionService) OnDeployed(f func(ctx context.Context, api uuid.UUID)) {
	s.deployed = f
}

func NewApiDefinitionService(repo *repository.ApiDefinitionRepository, deployRepo *repository.ApiDeploymentRepository, registry *APISIXClientRegistry, secretResolver *SecretResolver, logger *zap.Logger) *ApiDefinitionService {
	return &ApiDefinitionService{repo: repo, deployRepo: deployRepo, registry: registry, secretResolver: secretResolver, logger: logger}
}

// getClient resolves the APISIX client for the given environment ID.
func (s *ApiDefinitionService) getClient(ctx context.Context, envID uuid.UUID) (*APISIXClient, error) {
	return s.registry.GetClient(ctx, envID)
}

func (s *ApiDefinitionService) Get(ctx context.Context, id uuid.UUID) (*model.ApiDefinition, error) {
	return s.repo.GetByID(ctx, id)
}

func (s *ApiDefinitionService) List(ctx context.Context, page, pageSize int, search, syncStatus, lifecycleStatus, apiGroupID string) ([]model.ApiDefinition, int, error) {
	return s.repo.List(ctx, page, pageSize, search, syncStatus, lifecycleStatus, apiGroupID)
}

func (s *ApiDefinitionService) Create(ctx context.Context, req *model.CreateApiDefinitionRequest, userID *uuid.UUID) (*model.ApiDefinition, error) {
	groupID := uuid.New()
	d := &model.ApiDefinition{
		Name:            req.Name,
		Description:     req.Description,
		Definition:      req.Definition,
		SyncStatus:      "draft",
		CreatedBy:       userID,
		Version:         "v1",
		ApiGroupID:      groupID,
		LifecycleStatus: model.LifecycleDraft,
	}
	if err := s.repo.Create(ctx, d); err != nil {
		return nil, fmt.Errorf("creating api definition: %w", err)
	}
	return d, nil
}

func (s *ApiDefinitionService) Update(ctx context.Context, id uuid.UUID, req *model.UpdateApiDefinitionRequest) (*model.ApiDefinition, error) {
	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, nil
	}

	// Determine new sync status
	newStatus := "draft"
	if existing.SyncStatus == "synced" {
		newStatus = "out_of_sync"
	} else if existing.SyncStatus == "out_of_sync" {
		newStatus = "out_of_sync"
	}

	if err := s.repo.Update(ctx, id, req.Name, req.Description, req.Definition, newStatus); err != nil {
		return nil, err
	}

	return s.repo.GetByID(ctx, id)
}

func (s *ApiDefinitionService) Delete(ctx context.Context, id uuid.UUID) error {
	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if existing == nil {
		return fmt.Errorf("not found")
	}

	// If deployed, remove from APISIX (use default environment for now)
	if existing.ServiceID != nil && *existing.ServiceID != "" {
		client, clientErr := s.getClient(ctx, uuid.Nil)
		if clientErr != nil {
			s.logger.Warn("failed to get APISIX client for delete", zap.Error(clientErr))
		} else {
			// Delete all routes tracked in route_ids
			var routeIDs []string
			if err := json.Unmarshal(existing.RouteIDs, &routeIDs); err == nil {
				for _, rid := range routeIDs {
					if delErr := client.Delete(ctx, "routes", rid); delErr != nil {
						s.logger.Warn("failed to delete APISIX route", zap.String("id", rid), zap.Error(delErr))
					}
				}
			}
			// Delete service
			if delErr := client.Delete(ctx, "services", *existing.ServiceID); delErr != nil {
				s.logger.Warn("failed to delete APISIX service", zap.String("id", *existing.ServiceID), zap.Error(delErr))
			}
		}
	}

	return s.repo.Delete(ctx, id)
}

// flowRouteMapping tracks APISIX route IDs per strategy for a single flow.
type flowRouteMapping struct {
	flowIndex int
	routeIDs  map[string]string // strategy -> APISIX route ID ("path", "header", "default")
}

// Deploy pushes the API definition to APISIX for the given environment.
func (s *ApiDefinitionService) Deploy(ctx context.Context, id uuid.UUID, envID uuid.UUID, deployedBy *uuid.UUID) (*model.ApiDefinition, error) {
	return s.deploy(ctx, id, envID, deployedBy, nil)
}

// DeploySnapshot deploys definition, a snapshot of the API's definition
// (a promotion's approved one), to envID. When it differs from the editable
// definition, the editable one is left as it is: edits made since the
// snapshot are kept, still to be deployed, and only the environment's
// deployment record holds the snapshot.
func (s *ApiDefinitionService) DeploySnapshot(ctx context.Context, id uuid.UUID, envID uuid.UUID, deployedBy *uuid.UUID, definition json.RawMessage) (*model.ApiDefinition, error) {
	if len(definition) == 0 {
		return nil, fmt.Errorf("deploying a snapshot: no definition")
	}
	return s.deploy(ctx, id, envID, deployedBy, definition)
}

// deploy deploys the API's editable definition, or snapshot when one is given.
func (s *ApiDefinitionService) deploy(ctx context.Context, id uuid.UUID, envID uuid.UUID, deployedBy *uuid.UUID, snapshot json.RawMessage) (*model.ApiDefinition, error) {
	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("not found")
	}
	definition := existing.Definition
	// pinned: a snapshot other than the editable definition goes out.
	pinned := false
	if snapshot != nil {
		same, err := sameJSON(snapshot, existing.Definition)
		if err != nil {
			return nil, fmt.Errorf("comparing the snapshot: %w", err)
		}
		definition, pinned = snapshot, !same
	}

	// Only validate what will be sent. A promotion may carry a legacy
	// GraphQL filter, or the editor may have acquired one since approval.
	if err := refuseGraphQLMatch(definition); err != nil {
		return nil, err
	}

	// One environment for the gateway and the deployment record: without
	// one named, the default.
	envID = s.registry.Environment(ctx, envID)
	client, err := s.getClient(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("resolving APISIX client: %w", err)
	}

	// Parse the definition to extract APISIX payloads
	var def struct {
		Name             string                 `json:"name"`
		Description      string                 `json:"description"`
		Status           string                 `json:"status"`
		Endpoint         map[string]interface{} `json:"endpoint"`
		Hosts            []string               `json:"hosts"`
		ContextPath      string                 `json:"context_path"`
		RoutingMode      string                 `json:"routing_mode"`
		IsDefaultVersion bool                   `json:"is_default_version"`
		Flows            []struct {
			ID         string                       `json:"id"`
			RouteID    *string                      `json:"routeId"`
			RouteIDs   map[string]string             `json:"routeIds"`
			Name       string                       `json:"name"`
			Entrypoint map[string]interface{}        `json:"entrypoint"`
			Policies   []struct {
				Name    string                 `json:"name"`
				Enabled bool                   `json:"enabled"`
				Config  map[string]interface{} `json:"config"`
			} `json:"policies"`
		} `json:"flows"`
		ServiceID *string           `json:"serviceId"`
		Labels    map[string]string `json:"labels"`
	}

	if err := json.Unmarshal(definition, &def); err != nil {
		return nil, fmt.Errorf("parsing definition: %w", err)
	}

	// The routes this environment holds from its last deployment, read
	// before anything is written to the gateway.
	var envRouteIDs []string
	if s.deployRepo != nil && envID != uuid.Nil {
		prev, err := s.deployRepo.GetByAPIAndEnv(ctx, id, envID)
		if err != nil {
			return nil, fmt.Errorf("reading the environment's deployment: %w", err)
		}
		if prev != nil && len(prev.RouteIDs) > 0 {
			if err := json.Unmarshal(prev.RouteIDs, &envRouteIDs); err != nil {
				return nil, fmt.Errorf("reading the environment's deployment: %w", err)
			}
		}
	}

	// Default routing mode — "none" means no version in URI or headers
	routingMode := def.RoutingMode
	if routingMode == "" {
		routingMode = "none"
	}

	// Build upstream from endpoint
	upstream := buildUpstream(def.Endpoint)

	// Build service payload
	servicePayload := map[string]interface{}{
		"name":     def.Name,
		"desc":     def.Description,
		"upstream": upstream,
	}
	if def.Labels != nil {
		servicePayload["labels"] = def.Labels
	}

	serviceJSON, _ := json.Marshal(servicePayload)

	// Create or update APISIX Service
	var serviceID string
	if existing.ServiceID != nil && *existing.ServiceID != "" {
		serviceID = *existing.ServiceID
		if _, err := client.Update(ctx, "services", serviceID, serviceJSON); err != nil {
			return nil, fmt.Errorf("updating APISIX service: %w", err)
		}
	} else {
		respBody, err := client.Create(ctx, "services", serviceJSON)
		if err != nil {
			return nil, fmt.Errorf("creating APISIX service: %w", err)
		}
		serviceID = extractID(respBody)
		if serviceID == "" {
			return nil, fmt.Errorf("failed to get service ID from APISIX response")
		}
	}

	// Track existing route IDs for cleanup: the API's last deployment's,
	// and this environment's own (a promotion's snapshot may have put
	// others there).
	var oldRouteIDs []string
	if existing.RouteIDs != nil {
		json.Unmarshal(existing.RouteIDs, &oldRouteIDs)
	}
	oldRouteIDs = append(oldRouteIDs, envRouteIDs...)

	// Create/update routes — each flow may generate multiple routes
	allNewRouteIDs := make([]string, 0, len(def.Flows)*3)
	usedRouteIDs := map[string]bool{}

	flowMappings := make([]flowRouteMapping, len(def.Flows))

	for i, flow := range def.Flows {
		// Build plugins map
		plugins := map[string]interface{}{}
		for _, p := range flow.Policies {
			if p.Enabled {
				plugins[p.Name] = stripConsumerCredentials(p.Name, p.Config)
			}
		}

		// Strip context path from upstream requests (like Gravitee default behavior).
		// Injects proxy-rewrite with regex_uri so /payments/invoices → /invoices on upstream.
		injectProxyRewrite(plugins, def.ContextPath)

		// Route status
		routeStatus := 1
		if def.Status == "disabled" {
			routeStatus = 0
		}

		// Extract flow URI and hosts/methods
		flowURI, _ := flow.Entrypoint["uri"].(string)
		var hosts []interface{}
		if h, ok := flow.Entrypoint["hosts"].([]interface{}); ok {
			hosts = h
		}
		var methods []interface{}
		if m, ok := flow.Entrypoint["methods"].([]interface{}); ok {
			methods = m
		}

		// Initialize route IDs map from existing flow
		existingRouteIDs := flow.RouteIDs
		if existingRouteIDs == nil {
			existingRouteIDs = map[string]string{}
		}
		// Backcompat: if flow has routeId but no routeIds, treat as "path"
		if flow.RouteID != nil && *flow.RouteID != "" && len(existingRouteIDs) == 0 {
			existingRouteIDs["path"] = *flow.RouteID
		}

		newFlowRouteIDs := map[string]string{}

		// Determine which route strategies to generate
		type routeStrategy struct {
			key      string   // "path", "header", "default"
			uri      string
			vars     [][]interface{}
			nameSfx  string
			priority int
		}

		strategies := []routeStrategy{}

		if routingMode == "none" {
			resolvedURI := resolveBaseURI(def.ContextPath, flowURI)
			strategies = append(strategies, routeStrategy{
				key: "none", uri: resolvedURI,
			})
		}

		if routingMode == "path" || routingMode == "both" {
			resolvedURI := resolveVersionedURI(def.ContextPath, existing.Version, flowURI)
			strategies = append(strategies, routeStrategy{
				key: "path", uri: resolvedURI, nameSfx: "(path)",
			})
		}

		if routingMode == "header" || routingMode == "both" {
			resolvedURI := resolveBaseURI(def.ContextPath, flowURI)
			vars := [][]interface{}{
				{"http_x_api_version", "==", existing.Version},
			}
			strategies = append(strategies, routeStrategy{
				key: "header", uri: resolvedURI, vars: vars, nameSfx: "(header)",
			})
		}

		if def.IsDefaultVersion && (routingMode == "header" || routingMode == "both") {
			resolvedURI := resolveBaseURI(def.ContextPath, flowURI)
			strategies = append(strategies, routeStrategy{
				key: "default", uri: resolvedURI, nameSfx: "(default)", priority: -1,
			})
		}

		// If no strategies matched (shouldn't happen), fallback to simple mode
		if len(strategies) == 0 {
			strategies = append(strategies, routeStrategy{
				key: "path", uri: flowURI,
			})
		}

		for _, strat := range strategies {
			// Build route name
			routeName := def.Name
			if len(def.Flows) > 1 {
				routeName = fmt.Sprintf("%s - %s", def.Name, flow.Name)
			}
			if len(strategies) > 1 {
				routeName = fmt.Sprintf("%s %s", routeName, strat.nameSfx)
			}

			routePayload := map[string]interface{}{
				"name":       routeName,
				"desc":       def.Description,
				"uri":        strat.uri,
				"service_id": serviceID,
				"status":     routeStatus,
				"labels": map[string]string{
					"_fuseone_api":      serviceID,
					"_fuseone_strategy": strat.key,
				},
			}

			// Flow-level hosts override, otherwise API-level hosts
			if len(hosts) > 0 {
				routePayload["hosts"] = hosts
			} else if len(def.Hosts) > 0 {
				routePayload["hosts"] = def.Hosts
			}
			if len(methods) > 0 {
				routePayload["methods"] = methods
			}
			if len(plugins) > 0 {
				routePayload["plugins"] = plugins
			}
			if strat.vars != nil {
				routePayload["vars"] = strat.vars
			}
			if strat.priority != 0 {
				routePayload["priority"] = strat.priority
			}

			routeJSON, _ := json.Marshal(routePayload)

			existingID := existingRouteIDs[strat.key]

			if existingID != "" {
				// Update existing route
				if _, err := client.Update(ctx, "routes", existingID, routeJSON); err != nil {
					return nil, fmt.Errorf("updating APISIX route %s (%s): %w", existingID, strat.key, err)
				}
				newFlowRouteIDs[strat.key] = existingID
				allNewRouteIDs = append(allNewRouteIDs, existingID)
				usedRouteIDs[existingID] = true
			} else {
				// Create new route
				respBody, err := client.Create(ctx, "routes", routeJSON)
				if err != nil {
					return nil, fmt.Errorf("creating APISIX route (%s): %w", strat.key, err)
				}
				routeID := extractID(respBody)
				if routeID == "" {
					return nil, fmt.Errorf("failed to get route ID from APISIX response")
				}
				newFlowRouteIDs[strat.key] = routeID
				allNewRouteIDs = append(allNewRouteIDs, routeID)
				usedRouteIDs[routeID] = true
			}
		}

		// Remove routes from strategies no longer used
		for key, rid := range existingRouteIDs {
			if _, stillUsed := newFlowRouteIDs[key]; !stillUsed && rid != "" {
				if delErr := client.Delete(ctx, "routes", rid); delErr != nil {
					s.logger.Warn("failed to delete orphaned strategy route",
						zap.String("id", rid), zap.String("strategy", key), zap.Error(delErr))
				}
			}
		}

		flowMappings[i] = flowRouteMapping{flowIndex: i, routeIDs: newFlowRouteIDs}
	}

	// Auto-create/update consumers for auth plugins with credentials
	if err := s.ensureConsumersForAuthPlugins(ctx, client, def.Name, def.Flows); err != nil {
		s.logger.Warn("failed to auto-create consumers for auth plugins", zap.Error(err))
	}

	// Delete orphaned routes (from previous deploy)
	for _, oldID := range oldRouteIDs {
		if !usedRouteIDs[oldID] {
			if delErr := client.Delete(ctx, "routes", oldID); delErr != nil {
				s.logger.Warn("failed to delete orphaned APISIX route", zap.String("id", oldID), zap.Error(delErr))
			}
		}
	}

	// The gateway has the new configuration. Remember what it created
	// first: should recording the deployment fail, deploying again updates
	// the same service and routes. It is synced only once recorded.
	updatedDef := updateDefinitionWithRouteIDs(definition, serviceID, flowMappings)
	if pinned {
		// The editable definition is not what went out: only the
		// environment records the snapshot.
		if s.deployRepo != nil && envID != uuid.Nil {
			if _, err := s.deployRepo.Upsert(ctx, id, envID, serviceID, allNewRouteIDs, updatedDef, deployedBy); err != nil {
				return nil, fmt.Errorf("recording deployment: %w", err)
			}
		}
		if s.deployed != nil {
			s.deployed(ctx, id)
		}
		return s.repo.GetByID(ctx, id)
	}
	if err := s.repo.Update(ctx, id, existing.Name, existing.Description, updatedDef, "out_of_sync"); err != nil {
		return nil, fmt.Errorf("updating definition after deploy: %w", err)
	}
	if err := s.repo.SetGatewayIDs(ctx, id, serviceID, allNewRouteIDs); err != nil {
		return nil, fmt.Errorf("updating definition after deploy: %w", err)
	}

	if s.deployRepo != nil && envID != uuid.Nil {
		if _, err := s.deployRepo.Upsert(ctx, id, envID, serviceID, allNewRouteIDs, updatedDef, deployedBy); err != nil {
			return nil, fmt.Errorf("recording deployment: %w", err)
		}
	}

	if err := s.repo.SetDeployed(ctx, id, serviceID, allNewRouteIDs); err != nil {
		return nil, fmt.Errorf("setting deployed status: %w", err)
	}

	// Auto-transition lifecycle: draft -> active on deploy
	if existing.LifecycleStatus == model.LifecycleDraft {
		if err := s.repo.UpdateLifecycleStatus(ctx, id, model.LifecycleActive, nil); err != nil {
			s.logger.Warn("failed to auto-activate on deploy", zap.Error(err))
		}
	}

	if s.deployed != nil {
		s.deployed(ctx, id)
	}
	return s.repo.GetByID(ctx, id)
}

// resolveVersionedURI builds a path-versioned URI: /{version}{contextPath}{flowURI}
func resolveVersionedURI(contextPath, version, flowURI string) string {
	uri := "/" + version
	if contextPath != "" {
		uri += contextPath
	}
	if flowURI != "" && flowURI != "/" {
		uri += flowURI
	}
	if uri == "" {
		uri = "/"
	}
	return uri
}

// resolveBaseURI builds a URI without version: {contextPath}{flowURI}
func resolveBaseURI(contextPath, flowURI string) string {
	uri := contextPath
	if flowURI != "" && flowURI != "/" {
		uri += flowURI
	}
	if uri == "" {
		uri = "/"
	}
	return uri
}

// buildContextPathRewrite returns a proxy-rewrite config that strips the context
// path prefix before forwarding to the upstream. Returns nil if contextPath is
// empty or "/" (nothing to strip).
func buildContextPathRewrite(contextPath string) map[string]interface{} {
	if contextPath == "" || contextPath == "/" {
		return nil
	}
	// Uses a non-capturing alternation so group 1 never includes the leading slash:
	//   /teste/foo  → group 1 = "foo"  → replacement = "/foo"
	//   /teste      → group 1 = ""     → replacement = "/"
	return map[string]interface{}{
		"regex_uri": []string{
			"^" + contextPath + "(?:/(.*))?$", "/$1",
		},
	}
}

// injectProxyRewrite adds context-path stripping to the plugins map. If a
// proxy-rewrite config already exists it merges the regex_uri into it;
// otherwise it creates a new entry.
func injectProxyRewrite(plugins map[string]interface{}, contextPath string) {
	if plugins == nil {
		return
	}
	rewriteCfg := buildContextPathRewrite(contextPath)
	if rewriteCfg == nil {
		return
	}

	existing, ok := plugins["proxy-rewrite"]
	if ok {
		if m, ok := existing.(map[string]interface{}); ok {
			m["regex_uri"] = rewriteCfg["regex_uri"]
			return
		}
	}
	plugins["proxy-rewrite"] = rewriteCfg
}

// authConsumerFields lists fields that belong on the Consumer, not on the Route.
// These are stripped from plugin configs when deploying routes to APISIX.
var authConsumerFields = map[string][]string{
	"key-auth":   {"key"},
	"basic-auth": {"username", "password"},
	"jwt-auth":   {"key", "secret", "public_key", "algorithm", "exp", "base64_secret"},
	"hmac-auth":  {"key_id", "secret_key"},
	"ldap-auth":  {"user_dn"},
	"oidc-jwt":   {"client_id"},
}

// stripConsumerCredentials removes consumer-level credential fields from auth
// plugin configs so they are not sent to the APISIX Route. Credentials belong
// on the Consumer object, while the Route only needs behavioural settings
// (e.g. hide_credentials, header, query).
func stripConsumerCredentials(pluginName string, config map[string]interface{}) map[string]interface{} {
	fields, ok := authConsumerFields[pluginName]
	if !ok || config == nil {
		return config
	}
	cleaned := make(map[string]interface{}, len(config))
	for k, v := range config {
		cleaned[k] = v
	}
	for _, f := range fields {
		delete(cleaned, f)
	}
	return cleaned
}

// extractConsumerCredentials returns only the consumer-level credential fields
// from an auth plugin config. Returns nil if no credentials are present.
func extractConsumerCredentials(pluginName string, config map[string]interface{}) map[string]interface{} {
	fields, ok := authConsumerFields[pluginName]
	if !ok || config == nil {
		return nil
	}
	creds := map[string]interface{}{}
	for _, f := range fields {
		if v, exists := config[f]; exists {
			// Skip empty string values
			if s, ok := v.(string); ok && s == "" {
				continue
			}
			creds[f] = v
		}
	}
	if len(creds) == 0 {
		return nil
	}
	return creds
}

// ensureConsumersForAuthPlugins scans flow policies for auth plugins that have
// credential fields (e.g. key-auth with a "key"). For each, it creates or
// updates an APISIX consumer so the credentials work at runtime.
// Consumer username: slugified "{apiName}-{flowName}" to keep them traceable.
func (s *ApiDefinitionService) ensureConsumersForAuthPlugins(ctx context.Context, client *APISIXClient, apiName string, flows []struct {
	ID         string                `json:"id"`
	RouteID    *string               `json:"routeId"`
	RouteIDs   map[string]string     `json:"routeIds"`
	Name       string                `json:"name"`
	Entrypoint map[string]interface{} `json:"entrypoint"`
	Policies   []struct {
		Name    string                 `json:"name"`
		Enabled bool                   `json:"enabled"`
		Config  map[string]interface{} `json:"config"`
	} `json:"policies"`
}) error {
	for _, flow := range flows {
		for _, p := range flow.Policies {
			if !p.Enabled {
				continue
			}
			creds := extractConsumerCredentials(p.Name, p.Config)
			if creds == nil {
				continue
			}

			// Resolve $secret://local/... references to plaintext values
			if s.secretResolver != nil {
				resolved, err := s.secretResolver.ResolveConfig(ctx, creds)
				if err != nil {
					return fmt.Errorf("resolving secrets for plugin %s: %w", p.Name, err)
				}
				creds = resolved
			}

			// Build a deterministic consumer username from the API + flow
			username := sanitizeConsumerUsername(apiName, flow.Name)

			consumerPayload := map[string]interface{}{
				"username": username,
				"desc":     fmt.Sprintf("Auto-created by API \"%s\", flow \"%s\"", apiName, flow.Name),
				"plugins": map[string]interface{}{
					p.Name: creds,
				},
			}

			payloadJSON, _ := json.Marshal(consumerPayload)

			if _, err := client.CreateWithID(ctx, "consumers", username, payloadJSON); err != nil {
				return fmt.Errorf("creating/updating consumer %q for plugin %s: %w", username, p.Name, err)
			}

			s.logger.Info("auto-created consumer for auth plugin",
				zap.String("consumer", username),
				zap.String("plugin", p.Name),
				zap.String("api", apiName),
			)
		}
	}
	return nil
}

// sanitizeConsumerUsername creates a URL-safe consumer username from API and flow names.
func sanitizeConsumerUsername(apiName, flowName string) string {
	name := strings.ToLower(apiName)
	if flowName != "" && flowName != "Default Flow" {
		name += "-" + strings.ToLower(flowName)
	}
	// Replace spaces and special chars with hyphens
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteRune('-')
		}
	}
	result := b.String()
	// Collapse multiple hyphens
	for strings.Contains(result, "--") {
		result = strings.ReplaceAll(result, "--", "-")
	}
	return strings.Trim(result, "-")
}

// Clone creates a copy of an API definition with an incremented version.
func (s *ApiDefinitionService) Clone(ctx context.Context, id uuid.UUID, req *model.CloneApiDefinitionRequest, userID *uuid.UUID) (*model.ApiDefinition, error) {
	source, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if source == nil {
		return nil, fmt.Errorf("not found")
	}

	nextVersion := req.Version
	if nextVersion == "" {
		nextVersion = incrementVersion(source.Version)
	}

	cleanedDef := clearAPISIXIDsFromDefinition(source.Definition)

	cloned := &model.ApiDefinition{
		Name:            source.Name,
		Description:     source.Description,
		Definition:      cleanedDef,
		SyncStatus:      "draft",
		CreatedBy:       userID,
		Version:         nextVersion,
		ApiGroupID:      source.ApiGroupID,
		ClonedFromID:    &source.ID,
		LifecycleStatus: model.LifecycleDraft,
	}

	if err := s.repo.Create(ctx, cloned); err != nil {
		return nil, fmt.Errorf("cloning api definition: %w", err)
	}
	return cloned, nil
}

// Deprecate marks an active API as deprecated and injects deprecation headers in APISIX.
func (s *ApiDefinitionService) Deprecate(ctx context.Context, id uuid.UUID, req *model.DeprecateApiDefinitionRequest) (*model.ApiDefinition, error) {
	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("not found")
	}
	if existing.LifecycleStatus != model.LifecycleActive {
		return nil, fmt.Errorf("only active APIs can be deprecated (current: %s)", existing.LifecycleStatus)
	}

	if err := s.repo.UpdateLifecycleStatus(ctx, id, model.LifecycleDeprecated, req.SunsetDate); err != nil {
		return nil, fmt.Errorf("updating lifecycle: %w", err)
	}

	// Inject deprecation headers via APISIX
	if existing.ServiceID != nil && *existing.ServiceID != "" {
		if client, err := s.getClient(ctx, uuid.Nil); err == nil {
			s.injectDeprecationHeaders(ctx, client, existing, req.SunsetDate)
		}
	}

	return s.repo.GetByID(ctx, id)
}

// Retire marks a deprecated API as retired and configures APISIX to return 410 Gone.
func (s *ApiDefinitionService) Retire(ctx context.Context, id uuid.UUID) (*model.ApiDefinition, error) {
	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("not found")
	}
	if existing.LifecycleStatus != model.LifecycleDeprecated {
		return nil, fmt.Errorf("only deprecated APIs can be retired (current: %s)", existing.LifecycleStatus)
	}

	if err := s.repo.UpdateLifecycleStatus(ctx, id, model.LifecycleRetired, existing.SunsetDate); err != nil {
		return nil, fmt.Errorf("updating lifecycle: %w", err)
	}

	// Configure APISIX routes to return 410 Gone
	if existing.ServiceID != nil && *existing.ServiceID != "" {
		if client, err := s.getClient(ctx, uuid.Nil); err == nil {
			s.retireInAPISIX(ctx, client, existing)
		}
	}

	return s.repo.GetByID(ctx, id)
}

// Undeprecate reactivates a deprecated API and removes deprecation headers from APISIX.
func (s *ApiDefinitionService) Undeprecate(ctx context.Context, id uuid.UUID) (*model.ApiDefinition, error) {
	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("not found")
	}
	if existing.LifecycleStatus != model.LifecycleDeprecated {
		return nil, fmt.Errorf("only deprecated APIs can be reactivated (current: %s)", existing.LifecycleStatus)
	}

	if err := s.repo.UpdateLifecycleStatus(ctx, id, model.LifecycleActive, nil); err != nil {
		return nil, fmt.Errorf("updating lifecycle: %w", err)
	}

	// Remove deprecation headers from APISIX routes
	if existing.ServiceID != nil && *existing.ServiceID != "" {
		if client, err := s.getClient(ctx, uuid.Nil); err == nil {
			s.removeDeprecationHeaders(ctx, client, existing)
		}
	}

	return s.repo.GetByID(ctx, id)
}

// GetVersions returns all versions of an API group.
func (s *ApiDefinitionService) GetVersions(ctx context.Context, apiGroupID uuid.UUID) ([]model.ApiDefinition, error) {
	return s.repo.ListByGroup(ctx, apiGroupID)
}

// DiffBetweenEnvs compares the definition snapshots between two environments for an API.
func (s *ApiDefinitionService) DiffBetweenEnvs(ctx context.Context, apiDefID, envA, envB uuid.UUID) (*model.DiffResult, error) {
	if s.deployRepo == nil {
		return nil, fmt.Errorf("deployment tracking not available")
	}

	deployA, err := s.deployRepo.GetByAPIAndEnv(ctx, apiDefID, envA)
	if err != nil {
		return nil, fmt.Errorf("getting deployment for env A: %w", err)
	}
	if deployA == nil {
		return nil, fmt.Errorf("API not deployed in environment A")
	}

	deployB, err := s.deployRepo.GetByAPIAndEnv(ctx, apiDefID, envB)
	if err != nil {
		return nil, fmt.Errorf("getting deployment for env B: %w", err)
	}
	if deployB == nil {
		return nil, fmt.Errorf("API not deployed in environment B")
	}

	return ComputeDiff(deployA.DefinitionSnapshot, deployB.DefinitionSnapshot)
}

// ListDeployments returns all per-environment deployments for an API.
func (s *ApiDefinitionService) ListDeployments(ctx context.Context, apiDefID uuid.UUID) ([]model.ApiDeployment, error) {
	if s.deployRepo == nil {
		return nil, nil
	}
	return s.deployRepo.ListByAPI(ctx, apiDefID)
}

// --- APISIX Deprecation Helpers ---

func (s *ApiDefinitionService) injectDeprecationHeaders(ctx context.Context, client *APISIXClient, api *model.ApiDefinition, sunsetDate *time.Time) {
	var routeIDs []string
	if err := json.Unmarshal(api.RouteIDs, &routeIDs); err != nil {
		return
	}

	headers := map[string]string{
		"Deprecation": "true",
	}
	if sunsetDate != nil {
		headers["Sunset"] = sunsetDate.UTC().Format(time.RFC1123)
	}

	// Check for a newer active version to build Link header
	successor, _ := s.repo.GetActiveVersionInGroup(ctx, api.ApiGroupID, api.ID)
	if successor != nil {
		var sucDef struct {
			Flows []struct {
				Entrypoint struct {
					URI string `json:"uri"`
				} `json:"entrypoint"`
			} `json:"flows"`
		}
		if err := json.Unmarshal(successor.Definition, &sucDef); err == nil && len(sucDef.Flows) > 0 {
			headers["Link"] = fmt.Sprintf(`<%s>; rel="successor-version"`, sucDef.Flows[0].Entrypoint.URI)
		}
	}

	for _, rid := range routeIDs {
		s.patchRouteHeaders(ctx, client, rid, headers, nil)
	}
}

func (s *ApiDefinitionService) removeDeprecationHeaders(ctx context.Context, client *APISIXClient, api *model.ApiDefinition) {
	var routeIDs []string
	if err := json.Unmarshal(api.RouteIDs, &routeIDs); err != nil {
		return
	}

	for _, rid := range routeIDs {
		// Remove the response-rewrite plugin entirely
		patch := map[string]interface{}{
			"plugins": map[string]interface{}{
				"response-rewrite": nil,
			},
		}
		patchJSON, _ := json.Marshal(patch)
		if _, err := client.Patch(ctx, "routes", rid, patchJSON); err != nil {
			s.logger.Warn("failed to remove deprecation headers",
				zap.String("route_id", rid), zap.Error(err))
		}
	}
}

func (s *ApiDefinitionService) retireInAPISIX(ctx context.Context, client *APISIXClient, api *model.ApiDefinition) {
	var routeIDs []string
	if err := json.Unmarshal(api.RouteIDs, &routeIDs); err != nil {
		return
	}

	for _, rid := range routeIDs {
		patch := map[string]interface{}{
			"plugins": map[string]interface{}{
				"response-rewrite": map[string]interface{}{
					"status_code": 410,
					"body":        `{"error":{"code":"API_RETIRED","message":"This API version has been retired."}}`,
					"headers": map[string]interface{}{
						"set": map[string]string{
							"Content-Type": "application/json",
						},
					},
				},
			},
		}
		patchJSON, _ := json.Marshal(patch)
		if _, err := client.Patch(ctx, "routes", rid, patchJSON); err != nil {
			s.logger.Warn("failed to retire route in APISIX",
				zap.String("route_id", rid), zap.Error(err))
		}
	}
}

func (s *ApiDefinitionService) patchRouteHeaders(ctx context.Context, client *APISIXClient, routeID string, setHeaders map[string]string, removeHeaders []string) {
	plugin := map[string]interface{}{
		"headers": map[string]interface{}{},
	}
	h := plugin["headers"].(map[string]interface{})
	if len(setHeaders) > 0 {
		h["set"] = setHeaders
	}
	if len(removeHeaders) > 0 {
		h["remove"] = removeHeaders
	}

	patch := map[string]interface{}{
		"plugins": map[string]interface{}{
			"response-rewrite": plugin,
		},
	}
	patchJSON, _ := json.Marshal(patch)

	if _, err := client.Patch(ctx, "routes", routeID, patchJSON); err != nil {
		s.logger.Warn("failed to patch route headers",
			zap.String("route_id", routeID), zap.Error(err))
	}
}

// --- Version Helpers ---

func incrementVersion(v string) string {
	if strings.HasPrefix(v, "v") {
		num, err := strconv.Atoi(v[1:])
		if err == nil {
			return fmt.Sprintf("v%d", num+1)
		}
	}
	return v + "-clone"
}

func clearAPISIXIDsFromDefinition(def json.RawMessage) json.RawMessage {
	var m map[string]interface{}
	if err := json.Unmarshal(def, &m); err != nil {
		return def
	}
	delete(m, "serviceId")
	if flows, ok := m["flows"].([]interface{}); ok {
		for _, f := range flows {
			if fm, ok := f.(map[string]interface{}); ok {
				delete(fm, "routeId")
				delete(fm, "routeIds")
			}
		}
	}
	result, _ := json.Marshal(m)
	return result
}

// --- Existing Helpers ---

func buildUpstream(endpoint map[string]interface{}) map[string]interface{} {
	upstream := map[string]interface{}{}

	for _, key := range []string{
		"type", "scheme", "nodes", "retries", "retry_timeout",
		"pass_host", "upstream_host", "timeout",
		"hash_on", "key", "keepalive_pool", "checks", "tls",
		"service_name", "discovery_type",
	} {
		if v, ok := endpoint[key]; ok && v != nil {
			upstream[key] = v
		}
	}

	if ph, ok := upstream["pass_host"]; ok && ph != "rewrite" {
		delete(upstream, "upstream_host")
	}

	if t, ok := upstream["type"]; ok && t != "chash" {
		delete(upstream, "hash_on")
		delete(upstream, "key")
	}

	return upstream
}

func extractID(respBody json.RawMessage) string {
	var resp struct {
		Value struct {
			ID string `json:"id"`
		} `json:"value"`
	}
	if err := json.Unmarshal(respBody, &resp); err == nil && resp.Value.ID != "" {
		return resp.Value.ID
	}

	var resp2 struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(respBody, &resp2); err == nil {
		parts := splitKey(resp2.Key)
		if len(parts) > 0 {
			return parts[len(parts)-1]
		}
	}

	return ""
}

func splitKey(key string) []string {
	parts := []string{}
	current := ""
	for _, c := range key {
		if c == '/' {
			if current != "" {
				parts = append(parts, current)
			}
			current = ""
		} else {
			current += string(c)
		}
	}
	if current != "" {
		parts = append(parts, current)
	}
	return parts
}

// updateDefinitionWithRouteIDs writes serviceId and per-flow routeId/routeIds into the definition JSON.
func updateDefinitionWithRouteIDs(definition json.RawMessage, serviceID string, flowMappings []flowRouteMapping) json.RawMessage {
	var defMap map[string]interface{}
	if err := json.Unmarshal(definition, &defMap); err != nil {
		return definition
	}

	defMap["serviceId"] = serviceID

	if flowsRaw, ok := defMap["flows"].([]interface{}); ok {
		for _, fm := range flowMappings {
			if fm.flowIndex < len(flowsRaw) {
				if flowMap, ok := flowsRaw[fm.flowIndex].(map[string]interface{}); ok {
					// Set routeIds map
					flowMap["routeIds"] = fm.routeIDs
					// Set primary routeId for backward compat (prefer "path", then first available)
					if pid, ok := fm.routeIDs["path"]; ok {
						flowMap["routeId"] = pid
					} else {
						for _, rid := range fm.routeIDs {
							flowMap["routeId"] = rid
							break
						}
					}
				}
			}
		}
	}

	updated, err := json.Marshal(defMap)
	if err != nil {
		return definition
	}
	return updated
}

// sameJSON tells whether a and b hold the same JSON value, whatever their
// spacing and key order.
func sameJSON(a, b json.RawMessage) (bool, error) {
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, &y); err != nil {
		return false, err
	}
	return jsonEqual(x, y), nil
}
