// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/jsonvalue"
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
	// beforeAdhesionMark, in tests, runs between the switch to plans mode
	// and the adhesion's mark.
	beforeAdhesionMark func(ctx context.Context) error
}

// OnDeployed hands f each API once a deployment of it is recorded (its
// subscribers' plans follow it to the environment).
func (s *ApiDefinitionService) OnDeployed(f func(ctx context.Context, api uuid.UUID)) {
	s.deployed = f
}

func NewApiDefinitionService(repo *repository.ApiDefinitionRepository, deployRepo *repository.ApiDeploymentRepository, registry *APISIXClientRegistry, secretResolver *SecretResolver, logger *zap.Logger) *ApiDefinitionService {
	s := &ApiDefinitionService{repo: repo, deployRepo: deployRepo, registry: registry, secretResolver: secretResolver, logger: logger}
	if deployRepo != nil {
		// Whatever a publication deploys, it leaves no route over an API
		// that adhered to plans.
		deployRepo.SetPublicationGuard(s.CheckPublishedOverlaps)
	}
	return s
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
	d, _, err := s.Replace(ctx, id, req)
	return d, err
}

// Replace replaces the definition with id, and tells whether anything
// changed: what is stored, sent again, leaves it as it is, in sync with its
// deployments if it was. Nil when there is no such definition.
func (s *ApiDefinitionService) Replace(ctx context.Context, id uuid.UUID, req *model.UpdateApiDefinitionRequest) (*model.ApiDefinition, bool, error) {
	return s.repo.Replace(ctx, id, req.Name, req.Description, req.Definition)
}

// GetBySlug is the definition the slug names, or nil.
func (s *ApiDefinitionService) GetBySlug(ctx context.Context, slug string) (*model.ApiDefinition, error) {
	return s.repo.GetBySlug(ctx, slug)
}

// UpsertBySlug creates the draft the slug names, or replaces the one it
// names. The client sends its definition as it writes it: the IDs the
// gateway gave the stored one are kept (keepPublishedIDs), so a definition
// sent again unchanged changes nothing.
func (s *ApiDefinitionService) UpsertBySlug(ctx context.Context, slug string, req *model.UpdateApiDefinitionRequest, userID *uuid.UUID) (*model.ApiDefinition, repository.Upserted, error) {
	return s.repo.UpsertBySlug(ctx, slug, req.Name, req.Description, req.Definition, userID, keepPublishedIDs)
}

// keepPublishedIDs gives the definition sent the IDs a deployment wrote
// into the stored one, where the definition sent has none: the service's
// (serviceId) and, by the flow's id, each flow's routes (routeIds and
// routeId). A deployment finds its routes by them; without them it would
// make new ones. A flow without an id, or whose id two flows share, keeps
// nothing. What the client sends is never replaced.
func keepPublishedIDs(stored, sent json.RawMessage) (json.RawMessage, error) {
	decode := func(raw json.RawMessage) map[string]any {
		var m map[string]any
		if jsonvalue.Decode(raw, &m) != nil {
			return nil
		}
		return m
	}
	prev, next := decode(stored), decode(sent)
	if prev == nil || next == nil {
		return sent, nil
	}
	absent := func(m map[string]any, k string) bool { v, ok := m[k]; return !ok || v == nil }
	kept := false
	keep := func(from, to map[string]any, k string) {
		if v, ok := from[k]; ok && v != nil && absent(to, k) {
			to[k] = v
			kept = true
		}
	}
	keep(prev, next, "serviceId")
	flows := func(m map[string]any) map[string]map[string]any {
		byID := map[string]map[string]any{}
		seen := map[string]int{}
		list, _ := m["flows"].([]any)
		for _, f := range list {
			flow, _ := f.(map[string]any)
			if id, _ := flow["id"].(string); id != "" {
				seen[id]++
				byID[id] = flow
			}
		}
		for id, n := range seen {
			if n > 1 {
				delete(byID, id)
			}
		}
		return byID
	}
	previous := flows(prev)
	for id, flow := range flows(next) {
		if before, ok := previous[id]; ok {
			keep(before, flow, "routeIds")
			keep(before, flow, "routeId")
		}
	}
	if !kept {
		return sent, nil
	}
	return json.Marshal(next)
}

// ErrConcurrentDeployment means the API was published again while it
// was being removed. Its deployment must be cleaned up before deletion.
var ErrConcurrentDeployment = errors.New("the API was deployed during deletion; retry the deletion")

// ErrDefinitionShape identifies a draft that cannot be decoded for deployment.
var ErrDefinitionShape = errors.New("parsing definition")

// ErrApiNotFound is an API definition that does not exist.
var ErrApiNotFound = errors.New("not found")

// ErrApiHasOpenPlans: an API is deleted once its plans are closed.
var ErrApiHasOpenPlans = errors.New("the API has open plans: close them first")

func (s *ApiDefinitionService) Delete(ctx context.Context, id uuid.UUID) error {
	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if existing == nil {
		return ErrApiNotFound
	}
	// Before anything leaves the gateway: an API with open plans stays whole.
	release, open, err := s.repo.GuardPlanDeletion(ctx, id)
	if err != nil {
		return err
	}
	if open {
		return ErrApiHasOpenPlans
	}
	if release == nil {
		return ErrConcurrentDeployment
	}
	defer release()

	// The editable copy can belong to another environment or be a draft
	// with no IDs. Deleting the API cascades to all of these records.
	if s.deployRepo != nil {
		records, err := s.deployRepo.ListByAPI(ctx, id)
		if err != nil {
			return fmt.Errorf("listing deployments for deletion: %w", err)
		}
		for _, d := range records {
			client, err := s.getClient(ctx, d.EnvironmentID)
			if err != nil {
				return err
			}
			// The inventory names environments only. Re-read the IDs
			// while holding the same revision lock as a deployment.
			err = s.deployRepo.RemovePublication(ctx, id, d.EnvironmentID, func(ctx context.Context, current model.ApiDeployment) error {
				return removeDeployment(ctx, client, current)
			})
			if err != nil {
				return fmt.Errorf("removing deployment in %s: %w", d.EnvironmentID, err)
			}
		}
		removed, err := s.repo.DeleteIfUndeployed(ctx, id)
		if err != nil {
			return openPlansError(err)
		}
		if !removed {
			return ErrConcurrentDeployment
		}
		return nil
	}
	if existing.ServiceID != nil {
		client, err := s.getClient(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		if err := removeDeployment(ctx, client, model.ApiDeployment{ServiceID: existing.ServiceID, RouteIDs: existing.RouteIDs}); err != nil {
			return err
		}
	}

	return openPlansError(s.repo.Delete(ctx, id))
}

// openPlansError is ErrApiHasOpenPlans for the refusal of a plan opened
// while the API was being deleted.
func openPlansError(err error) error {
	var state *repository.PlanStateError
	if errors.As(repository.PlanError(err), &state) && state.Constraint == "plans_open" {
		return ErrApiHasOpenPlans
	}
	return err
}

// Deletion is idempotent so that a partial cleanup can be retried.
func removePublishedResource(ctx context.Context, client *APISIXClient, kind, id string) error {
	err := client.Delete(ctx, kind, id)
	var gw *GatewayError
	if errors.As(err, &gw) && gw.Status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("deleting %s %s: %w", kind, id, err)
	}
	return nil
}

func removeDeployment(ctx context.Context, client *APISIXClient, d model.ApiDeployment) error {
	var ids []string
	if len(d.RouteIDs) > 0 {
		if err := json.Unmarshal(d.RouteIDs, &ids); err != nil {
			return err
		}
	}
	for _, rid := range ids {
		if err := removePublishedResource(ctx, client, "routes", rid); err != nil {
			return err
		}
	}
	if d.ServiceID != nil && *d.ServiceID != "" {
		return removePublishedResource(ctx, client, "services", *d.ServiceID)
	}
	return nil
}

// IDs from another environment are suggestions. A first write with a
// suggested ID must use create semantics, never an unconditional upsert.
// If the ID is already occupied, let the store allocate a local ID.
func publishResource(ctx context.Context, client *APISIXClient, kind, id string, owned bool, value map[string]any) (string, error) {
	if id != "" && !owned {
		_, err := client.Get(ctx, kind, id)
		var gw *GatewayError
		switch {
		case errors.As(err, &gw) && gw.Status == http.StatusNotFound:
			value["id"] = id
		case err != nil:
			return "", err
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	if owned && id != "" {
		_, err = client.Update(ctx, kind, id, raw)
		return id, err
	}
	response, err := client.Create(ctx, kind, raw)
	if err != nil {
		return "", err
	}
	created := extractID(response)
	if created == "" {
		return "", fmt.Errorf("missing id for %s", kind)
	}
	return created, nil
}

// flowRouteMapping tracks APISIX route IDs per strategy for a single flow.
type flowRouteMapping struct {
	flowIndex int
	routeIDs  map[string]string // strategy -> APISIX route ID ("path", "header", "default")
}

// Deploy pushes the API definition to APISIX for the given environment.
func (s *ApiDefinitionService) Deploy(ctx context.Context, id uuid.UUID, envID uuid.UUID, deployedBy *uuid.UUID) (*model.ApiDefinition, error) {
	return s.deploy(ctx, id, envID, deployedBy, nil, nil)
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
	return s.deploy(ctx, id, envID, deployedBy, definition, nil)
}

// promotionPublication is a promotion's, or its rollback's, deployment of a
// snapshot. after runs in the deployment's transaction, with the
// environment locked, once the snapshot is published: previous is the
// API's deployment there before, nil without one. What it writes in tx
// commits with the deployment, an error from it cancels the deployment,
// and it reads there what the caller returns.
//
// A rollback changes the target alone: the editable definition is left as
// it is even when it is the snapshot rolled back to, which is not deployed
// from it.
//
// plans is what governs access in what is deployed, frozen when the
// promotion was requested or deployed: its mode, settings and plan
// revisions (nil: not recorded). A publication never changes the target's
// mode, so one that does not fit it is refused (ErrPromotionPlans).
// previousPlans, given to after, is what governed access in the target
// before, nil when the API was not deployed there.
//
// stale: the request's review cannot run as it is (it recorded why it
// could not, or cannot be read). Once the mode fits, such a publication is
// refused (ErrPromotionReviewStale) before the target is checked for
// anything else: a new request is reviewed, and checked, as it is now.
type promotionPublication struct {
	rollback bool
	stale    bool
	plans    *repository.DeploymentPlans
	after    func(ctx context.Context, tx pgx.Tx, previous *model.ApiDeployment, previousPlans *repository.DeploymentPlans) error
}

type promotionKey struct{}

// promotionFits is why a promotion's publication does not fit a target in
// plans mode or not, or nil: checked before anything else in the target.
func promotionFits(p *promotionPublication, plansMode bool) error {
	switch promotionRefusal(p.plans, plansMode) {
	case refusalUnrecorded:
		return fmt.Errorf("%w: it did not record the plans it carries, and the API adhered to plans in the target; request the promotion again", ErrPromotionPlans)
	case refusalAdhereTarget:
		return fmt.Errorf("%w: the API did not adhere to plans in the target; adhere it there first", ErrPromotionPlans)
	case refusalLegacyTarget:
		return fmt.Errorf("%w: the API adhered to plans in the target, and this would take it back to legacy", ErrPromotionPlans)
	}
	if p.stale {
		return fmt.Errorf("%w: it was reviewed while it could not run; request the promotion again", ErrPromotionReviewStale)
	}
	return nil
}

// Why promoting plans (nil: not recorded) into a target in plans mode or
// not is refused; "" when it fits. A request tells its approver, the
// publication refuses it.
const (
	refusalUnrecorded   = "unrecorded"
	refusalAdhereTarget = "adhere_target"
	refusalLegacyTarget = "legacy_target"
)

func promotionRefusal(plans *repository.DeploymentPlans, plansMode bool) string {
	switch {
	case plans == nil && plansMode:
		return refusalUnrecorded
	case plans.Plans() && !plansMode:
		return refusalAdhereTarget
	case plans != nil && !plans.Plans() && plansMode:
		return refusalLegacyTarget
	}
	return ""
}

// ErrPromotionPlans: a promotion or a rollback that would change the
// target's mode, or that does not know the plans it deploys there.
var ErrPromotionPlans = errors.New("the promotion does not fit the target's plans")

// deployPromotion deploys definition, a snapshot of the API, to envID as
// publication says.
func (s *ApiDefinitionService) deployPromotion(ctx context.Context, id, envID uuid.UUID, deployedBy *uuid.UUID, definition json.RawMessage, publication promotionPublication) error {
	if len(definition) == 0 || publication.after == nil || s.deployRepo == nil || envID == uuid.Nil {
		return fmt.Errorf("incomplete promotion publication")
	}
	_, err := s.deploy(ctx, id, envID, deployedBy, definition, &publication)
	return err
}

// deploy deploys the API's editable definition, or snapshot when one is
// given; hook, when given, is a promotion's, and deploy then returns no
// definition.
func (s *ApiDefinitionService) deploy(ctx context.Context, id uuid.UUID, envID uuid.UUID, deployedBy *uuid.UUID, snapshot json.RawMessage, hook *promotionPublication) (*model.ApiDefinition, error) {
	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, ErrApiNotFound
	}
	definition := existing.Definition
	if snapshot != nil {
		definition = snapshot
	}

	// Only validate what will be sent. A promotion may carry a legacy
	// GraphQL filter, or the editor may have acquired one since approval.
	if err := refuseInvalidGraphQLMatch(definition); err != nil {
		return nil, err
	}
	if err := refuseUnsupportedPlugins(definition); err != nil {
		return nil, err
	}

	// One environment for the gateway and the deployment record: without
	// one named, the default.
	// A second default lookup could succeed after a transient failure
	// while envID is still zero, bypassing both Publish and Upsert.
	if envID == uuid.Nil && s.deployRepo != nil {
		env, err := s.registry.envRepo.GetDefault(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolving default deployment environment: %w", err)
		}
		if env == nil || env.ID == uuid.Nil {
			return nil, fmt.Errorf("no default deployment environment")
		}
		envID = env.ID
	}
	client, err := s.getClient(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("resolving APISIX client: %w", err)
	}

	publish := func(ctx context.Context) error {
		if hook == nil {
			return s.publish(ctx, existing, definition, client, envID, deployedBy, true)
		}
		previous, err := s.deployRepo.GetByAPIAndEnv(ctx, id, envID)
		if err != nil {
			return err
		}
		// Read before the publication replaces it, in its transaction.
		_, previousPlans, err := s.deployRepo.DeploymentState(ctx, id, envID)
		if err != nil {
			return err
		}
		ctx = context.WithValue(ctx, promotionKey{}, hook)
		if err := s.publish(ctx, existing, definition, client, envID, deployedBy, !hook.rollback); err != nil {
			return err
		}
		return hook.after(ctx, s.deployRepo.PublicationTx(ctx, envID), previous, previousPlans)
	}
	if s.deployRepo != nil && envID != uuid.Nil {
		err = s.deployRepo.Publish(ctx, envID, publish)
	} else {
		err = publish(ctx)
	}
	if err != nil {
		return nil, err
	}
	if s.deployed != nil {
		s.deployed(ctx, id)
	}
	if hook != nil {
		// The caller already has the transaction's result.
		return nil, nil
	}
	return s.repo.GetByID(ctx, id)
}

func (s *ApiDefinitionService) publish(ctx context.Context, existing *model.ApiDefinition, definition json.RawMessage, client *APISIXClient, envID uuid.UUID, deployedBy *uuid.UUID, syncEditor bool) error {
	id := existing.ID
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
			ID         string                 `json:"id"`
			RouteID    *string                `json:"routeId"`
			RouteIDs   map[string]string      `json:"routeIds"`
			Name       string                 `json:"name"`
			Entrypoint map[string]interface{} `json:"entrypoint"`
			Policies   []struct {
				Name    string                 `json:"name"`
				Enabled bool                   `json:"enabled"`
				Config  map[string]interface{} `json:"config"`
			} `json:"policies"`
		} `json:"flows"`
		ServiceID *string           `json:"serviceId"`
		Labels    map[string]string `json:"labels"`
	}

	if err := jsonvalue.Decode(definition, &def); err != nil {
		return fmt.Errorf("%w: %w", ErrDefinitionShape, err)
	}

	// An API adhered to plans here, or adhering, is deployed in plans mode:
	// what is written is checked before it is recorded.
	plansMode, adhering, err := s.plansMode(ctx, id, envID)
	if err != nil {
		return err
	}
	if plansMode && s.deployRepo != nil && envID != uuid.Nil {
		// Before anything here advances an access generation (see
		// LockPlansOf): the activation too, whose offline window advances
		// the environment's.
		if err := s.deployRepo.LockPlansOf(ctx, id, envID); err != nil {
			return err
		}
	}
	if err := s.activate(ctx, envID, adhering); err != nil {
		return err
	}
	promotion, _ := ctx.Value(promotionKey{}).(*promotionPublication)
	if promotion != nil {
		if err := promotionFits(promotion, plansMode); err != nil {
			return err
		}
	}

	// The routes this environment holds from its last deployment, read
	// before anything is written to the gateway.
	var localRoutes map[string]map[string]string
	var envRouteIDs []string
	var envServiceID string
	newAPI := true
	if s.deployRepo != nil && envID != uuid.Nil {
		prev, err := s.deployRepo.GetByAPIAndEnv(ctx, id, envID)
		if err != nil {
			return fmt.Errorf("reading the environment's deployment: %w", err)
		}
		newAPI = prev == nil
		if prev != nil && prev.ServiceID != nil {
			envServiceID = *prev.ServiceID
		}
		if existing.Slug != nil && prev != nil {
			localRoutes = deploymentRoutes(prev.DefinitionSnapshot)
			// A legacy edit by ID can still leave ambiguous flow IDs.
			seen := make(map[string]bool, len(def.Flows))
			for _, f := range def.Flows {
				if seen[f.ID] {
					delete(localRoutes, f.ID)
				}
				seen[f.ID] = true
			}
		}
		if prev != nil && len(prev.RouteIDs) > 0 {
			if err := json.Unmarshal(prev.RouteIDs, &envRouteIDs); err != nil {
				return fmt.Errorf("reading the environment's deployment: %w", err)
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

	// Only the destination's last deployment grants permission to
	// replace or delete resources there. Shared IDs are not ownership.
	preferred := envServiceID
	if preferred == "" && existing.ServiceID != nil {
		preferred = *existing.ServiceID
	}
	serviceID, err := publishResource(ctx, client, "services", preferred, envServiceID != "", servicePayload)
	if err != nil {
		return fmt.Errorf("publishing gateway service: %w", err)
	}
	oldRouteIDs := make(map[string]bool, len(envRouteIDs))
	for _, rid := range envRouteIDs {
		oldRouteIDs[rid] = true
	}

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

		// The flow's GraphQL filter: conditions added to each of its routes
		var graphqlVars [][]interface{}
		if raw, ok := flow.Entrypoint["graphql"]; ok {
			b, err := json.Marshal(raw)
			if err != nil {
				return fmt.Errorf("flow %q: %w", flow.Name, err)
			}
			m, err := readGraphQLMatch(b)
			if err != nil {
				return fmt.Errorf("flow %q: %w: %v", flow.Name, ErrGraphQLMatchInvalid, err)
			}
			if m != nil {
				graphqlVars = m.vars()
			}
		}

		// Determine which route strategies to generate
		type routeStrategy struct {
			key      string // "path", "header", "default"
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
				key: "default", uri: resolvedURI, nameSfx: "(default)", priority: -2,
			})
		}

		// If no strategies matched (shouldn't happen), fallback to simple mode
		if len(strategies) == 0 {
			strategies = append(strategies, routeStrategy{
				key: "path", uri: flowURI,
			})
		}

		// A flow with a GraphQL filter goes ahead of the flows on its level
		// that have none, which would take its operations: explicit
		// versions 1 and 0, the default version -1 and -2.
		if graphqlVars != nil {
			for i := range strategies {
				strategies[i].vars = append(append([][]interface{}{}, strategies[i].vars...), graphqlVars...)
				strategies[i].priority++
			}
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

			priorID := existingRouteIDs[strat.key]
			// A colliding ID on another target can leave that target's
			// replacement in the global editor. Reuse only IDs owned here.
			if local := localRoutes[flow.ID][strat.key]; local != "" && oldRouteIDs[local] && !oldRouteIDs[priorID] {
				priorID = local
			}
			routeID, err := publishResource(ctx, client, "routes", priorID, oldRouteIDs[priorID], routePayload)
			if err != nil {
				return fmt.Errorf("publishing route (%s): %w", strat.key, err)
			}
			newFlowRouteIDs[strat.key] = routeID
			allNewRouteIDs = append(allNewRouteIDs, routeID)
			usedRouteIDs[routeID] = true
		}

		flowMappings[i] = flowRouteMapping{flowIndex: i, routeIDs: newFlowRouteIDs}
	}

	// Auto-create/update consumers for auth plugins with credentials
	if err := s.ensureConsumersForAuthPlugins(ctx, client, def.Name, def.Flows); err != nil {
		s.logger.Warn("failed to auto-create consumers for auth plugins", zap.Error(err))
	}

	// This includes old strategies. Never discard the prior deployment
	// record while one of its routes still needs to be removed.
	for oldID := range oldRouteIDs {
		if !usedRouteIDs[oldID] {
			if err := removePublishedResource(ctx, client, "routes", oldID); err != nil {
				return err
			}
		}
	}

	if plansMode {
		if err := s.checkPlansMode(ctx, id, envID, serviceID, newAPI); err != nil {
			return err
		}
	}
	updatedDef := updateDefinitionWithRouteIDs(definition, serviceID, flowMappings)
	if s.deployRepo != nil && envID != uuid.Nil {
		mode := model.AuthModeLegacy
		if plansMode {
			mode = model.AuthModePlans
		}
		frozen := plansMode && promotion != nil
		if frozen {
			if err := s.deployRepo.FreezePlanSettings(ctx, envID, promotion.plans.Settings); err != nil {
				return err
			}
		}
		if _, err := s.deployRepo.UpsertInMode(ctx, id, envID, serviceID, allNewRouteIDs, updatedDef, deployedBy, mode); err != nil {
			return fmt.Errorf("recording deployment: %w", err)
		}
		if frozen {
			if err := s.deployRepo.FreezePlanSettings(ctx, envID, nil); err != nil {
				return err
			}
		}
	}
	if plansMode {
		// The plans it serves: a promotion's or a rollback's as they were
		// frozen, or else those published or deprecated now.
		record := func() error { return s.deployRepo.RecordDeploymentPlans(ctx, id, envID) }
		if promotion != nil {
			record = func() error { return s.deployRepo.RecordFrozenDeploymentPlans(ctx, id, envID, promotion.plans.Pairs) }
		}
		if err := record(); err != nil {
			return fmt.Errorf("recording the deployment's plans: %w", err)
		}
		// The deployment in plans mode first, then the mark.
		if err := s.deployRepo.SetPlansMode(ctx, id, envID, adhering, deployedBy, s.beforeAdhesionMark); err != nil {
			return err
		}
		// Bound last, to the deployment and revision now recorded.
		if err := s.deployRepo.BindRoutes(ctx, id, envID, allNewRouteIDs); err != nil {
			return err
		}
	}
	if !syncEditor {
		return nil
	}
	return s.repo.SavePublishedIDs(ctx, envID, id, existing.UpdatedAt, definition, updatedDef, serviceID, allNewRouteIDs)
}

// deploymentRoutes indexes the destination's last snapshot by flow and
// strategy. Never infer an association by position or from a duplicate.
func deploymentRoutes(snapshot json.RawMessage) map[string]map[string]string {
	var prev struct {
		Flows []struct {
			ID     string            `json:"id"`
			Routes map[string]string `json:"routeIds"`
		} `json:"flows"`
	}
	if json.Unmarshal(snapshot, &prev) != nil {
		return nil
	}
	ids := make(map[string]map[string]string, len(prev.Flows))
	for _, f := range prev.Flows {
		if f.ID == "" {
			continue
		}
		if _, duplicate := ids[f.ID]; duplicate {
			ids[f.ID] = nil
			continue
		}
		ids[f.ID] = f.Routes
	}
	return ids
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
	ID         string                 `json:"id"`
	RouteID    *string                `json:"routeId"`
	RouteIDs   map[string]string      `json:"routeIds"`
	Name       string                 `json:"name"`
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
		return nil, ErrApiNotFound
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
		return nil, ErrApiNotFound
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
		return nil, ErrApiNotFound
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
		return nil, ErrApiNotFound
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
	if def, err := s.repo.GetByID(ctx, apiDefID); err != nil {
		return nil, err
	} else if def == nil {
		return nil, ErrApiNotFound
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
	if err := jsonvalue.Decode(definition, &defMap); err != nil {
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
