// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// EventApiDeployer publishes the routes of Event APIs on fuseone-gw, per
// environment.
type EventApiDeployer struct {
	repo         *repository.EventApiRepository
	deployRepo   *repository.ApiDeploymentRepository
	registry     *APISIXClientRegistry
	upstreamNode string // host:port of the Event Gateway (e.g. "event-gateway:8090")
	logger       *zap.Logger
}

var (
	ErrEventApiNotFound = errors.New("event api not found")
	// ErrEnvironmentNotFound: the environment named does not exist.
	ErrEnvironmentNotFound = repository.ErrEnvironmentNotFound
	ErrEventApiBlankSlug   = errors.New("an Event API needs a non-blank slug")
	// ErrEventApiSnapshotSlug: a promotion's routes would map another slug
	// than the Event API's to its topic.
	ErrEventApiSnapshotSlug = errors.New("the Event API's slug changed since this was deployed: request a new promotion")
	// ErrEventApiDeployedMeanwhile: the Event API was deployed while it was
	// being deleted.
	ErrEventApiDeployedMeanwhile = errors.New("the Event API was deployed during deletion; retry the deletion")
)

// NewEventApiDeployer creates a new EventApiDeployer. deployRepo serializes
// the publications of an environment, the Event APIs' with the APIs'.
// eventGatewayURL is the full URL (e.g. "http://event-gateway:8090"); its
// host:port is the routes' upstream node.
func NewEventApiDeployer(repo *repository.EventApiRepository, deployRepo *repository.ApiDeploymentRepository, registry *APISIXClientRegistry, eventGatewayURL string, logger *zap.Logger) *EventApiDeployer {
	node := "event-gateway:8090" // fallback
	if u, err := url.Parse(eventGatewayURL); err == nil && u.Host != "" {
		node = u.Host
	}
	return &EventApiDeployer{repo: repo, deployRepo: deployRepo, registry: registry, upstreamNode: node, logger: logger}
}

// environment is envID, or the default environment for uuid.Nil.
func (d *EventApiDeployer) environment(ctx context.Context, envID uuid.UUID) (uuid.UUID, error) {
	if envID != uuid.Nil {
		env, err := d.registry.envRepo.GetByID(ctx, envID)
		if err != nil {
			return uuid.Nil, fmt.Errorf("loading environment %s: %w", envID, err)
		}
		if env == nil {
			return uuid.Nil, fmt.Errorf("%w: %s", ErrEnvironmentNotFound, envID)
		}
		return envID, nil
	}
	env, err := d.registry.envRepo.GetDefault(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("loading the default environment: %w", err)
	}
	if env == nil || env.ID == uuid.Nil {
		return uuid.Nil, fmt.Errorf("%w: no default environment", ErrEnvironmentNotFound)
	}
	return env.ID, nil
}

// eventPromotion is a promotion's, or its rollback's, deployment of a
// snapshot: after runs in the deployment's transaction once the routes are
// published, with previous the Event API's deployment in the environment
// before, nil without one. An error from it cancels the deployment.
type eventPromotion struct {
	after func(ctx context.Context, tx pgx.Tx, previous *model.EventApiDeployment) error
}

// Deploy publishes the Event API's routes in envID (the default
// environment for uuid.Nil), in place of the ones it had there.
func (d *EventApiDeployer) Deploy(ctx context.Context, id, envID uuid.UUID, deployedBy *uuid.UUID) (*model.EventApiDeployment, error) {
	return d.deploy(ctx, id, envID, deployedBy, nil, nil)
}

// deployPromotion publishes snapshot, a promotion's, in envID.
func (d *EventApiDeployer) deployPromotion(ctx context.Context, id, envID uuid.UUID, deployedBy *uuid.UUID, snapshot json.RawMessage, hook eventPromotion) error {
	if len(snapshot) == 0 || hook.after == nil || envID == uuid.Nil {
		return fmt.Errorf("incomplete promotion publication")
	}
	_, err := d.deploy(ctx, id, envID, deployedBy, snapshot, &hook)
	return err
}

func (d *EventApiDeployer) deploy(ctx context.Context, id, envID uuid.UUID, deployedBy *uuid.UUID, snapshot json.RawMessage, hook *eventPromotion) (*model.EventApiDeployment, error) {
	ea, err := d.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if ea == nil {
		return nil, ErrEventApiNotFound
	}
	if snapshot == nil {
		if snapshot, err = json.Marshal(ea.Snapshot()); err != nil {
			return nil, err
		}
	}
	var snap model.EventApiSnapshot
	if err := json.Unmarshal(snapshot, &snap); err != nil {
		return nil, fmt.Errorf("reading the Event API's snapshot: %w", err)
	}
	if strings.TrimSpace(snap.Slug) == "" {
		return nil, ErrEventApiBlankSlug
	}
	// Validate before removing a live route.
	var plugins map[string]interface{}
	if len(snap.Plugins) > 0 {
		if err := json.Unmarshal(snap.Plugins, &plugins); err != nil {
			return nil, fmt.Errorf("reading event API plugins: %w", err)
		}
	}
	for name, cfg := range plugins {
		if unsupportedActivePlugin(name, cfg) {
			return nil, fmt.Errorf("event API %q: %w: %s", snap.Slug, ErrUnsupportedPlugin, name)
		}
	}
	if envID, err = d.environment(ctx, envID); err != nil {
		return nil, err
	}
	client, err := d.registry.GetClient(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("resolving the gateway client: %w", err)
	}

	// The previous routes, the new ones and the deployment record change
	// in one transaction, the environment's publication.
	var deployed *model.EventApiDeployment
	err = d.deployRepo.Publish(ctx, envID, func(ctx context.Context) error {
		tx := d.deployRepo.PublicationTx(ctx, envID)
		slug, err := d.repo.LockForDeployment(ctx, tx, id)
		switch {
		case errors.Is(err, repository.ErrEventApiGone):
			return ErrEventApiNotFound
		case err != nil:
			return err
		case slug != snap.Slug:
			return ErrEventApiSnapshotSlug
		}
		previous, err := d.repo.GetDeploymentTx(ctx, tx, id, envID)
		if err != nil {
			return err
		}
		if previous != nil {
			if err := removeRoutes(ctx, client, previous.RouteIDs); err != nil {
				return err
			}
		}
		routeIDs, err := d.publishRoutes(ctx, client, ea.ID, snap, plugins)
		if err != nil {
			return err
		}
		if deployed, err = d.repo.UpsertDeployment(ctx, tx, id, envID, routeIDs, snapshot, deployedBy); err != nil {
			return fmt.Errorf("recording the deployment: %w", err)
		}
		if hook != nil {
			return hook.after(ctx, tx, previous)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return deployed, nil
}

// Undeploy removes the Event API's routes from envID (the default
// environment for uuid.Nil). Without a deployment there, it changes nothing.
func (d *EventApiDeployer) Undeploy(ctx context.Context, id, envID uuid.UUID) error {
	if ea, err := d.repo.GetByID(ctx, id); err != nil {
		return err
	} else if ea == nil {
		return ErrEventApiNotFound
	}
	envID, err := d.environment(ctx, envID)
	if err != nil {
		return err
	}
	return d.undeploy(ctx, id, envID)
}

func (d *EventApiDeployer) undeploy(ctx context.Context, id, envID uuid.UUID) error {
	client, err := d.registry.GetClient(ctx, envID)
	if err != nil {
		return fmt.Errorf("resolving the gateway client: %w", err)
	}
	return d.deployRepo.Publish(ctx, envID, func(ctx context.Context) error {
		tx := d.deployRepo.PublicationTx(ctx, envID)
		if _, err := d.repo.LockForDeployment(ctx, tx, id); errors.Is(err, repository.ErrEventApiGone) {
			return ErrEventApiNotFound
		} else if err != nil {
			return err
		}
		current, err := d.repo.GetDeploymentTx(ctx, tx, id, envID)
		if err != nil || current == nil {
			return err
		}
		if err := removeRoutes(ctx, client, current.RouteIDs); err != nil {
			return err
		}
		return d.repo.DeleteDeployment(ctx, tx, id, envID)
	})
}

// Delete removes the Event API's routes in every environment, then the
// Event API. An environment cleaned before a failure stays clean: a retry
// goes on with the others.
func (d *EventApiDeployer) Delete(ctx context.Context, id uuid.UUID) error {
	ea, err := d.repo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if ea == nil {
		return ErrEventApiNotFound
	}
	for _, dep := range ea.Deployments {
		if err := d.undeploy(ctx, id, dep.EnvironmentID); err != nil {
			return fmt.Errorf("removing the deployment in %s: %w", dep.EnvironmentID, err)
		}
	}
	removed, err := d.repo.DeleteIfUndeployed(ctx, id)
	if errors.Is(err, repository.ErrEventApiGone) {
		return ErrEventApiNotFound
	}
	if err != nil {
		return err
	}
	if !removed {
		return ErrEventApiDeployedMeanwhile
	}
	return nil
}

func removeRoutes(ctx context.Context, client *APISIXClient, ids json.RawMessage) error {
	var routeIDs []string
	if len(ids) > 0 {
		if err := json.Unmarshal(ids, &routeIDs); err != nil {
			return fmt.Errorf("reading the deployment's routes: %w", err)
		}
	}
	for _, rid := range routeIDs {
		if err := removePublishedResource(ctx, client, "routes", rid); err != nil {
			return err
		}
	}
	return nil
}

// publishRoutes creates a route per protocol with one in snap.
func (d *EventApiDeployer) publishRoutes(ctx context.Context, client *APISIXClient, id uuid.UUID, snap model.EventApiSnapshot, userPlugins map[string]interface{}) ([]string, error) {
	basePath := strings.TrimRight(snap.ContextPath, "/")
	upstream := func(streaming bool) map[string]interface{} {
		u := map[string]interface{}{
			"type":  "roundrobin",
			"nodes": map[string]int{d.upstreamNode: 1},
		}
		if streaming {
			// SSE and WebSocket connections stay open.
			u["timeout"] = map[string]int{"connect": 6, "send": 3600, "read": 3600}
		}
		return u
	}
	labels := map[string]string{
		"_fuseone_event_api":  id.String(),
		"_fuseone_managed_by": "event-api-deployer",
	}
	endpoints := []struct {
		on        bool
		name      string
		method    string
		streaming bool
		ws        bool
	}{
		{snap.RestProduce, "produce", "POST", false, false},
		{snap.RestConsume, "consume", "POST", false, false},
		{snap.SSEEnabled, "stream", "GET", true, false},
		{snap.WebsocketEnabled, "ws", "GET", true, true},
	}
	var routeIDs []string
	for _, e := range endpoints {
		if !e.on {
			continue
		}
		routeID, err := d.createRoute(ctx, client, routeCreateParams{
			name:       fmt.Sprintf("event-api:%s:%s", snap.Slug, e.name),
			uri:        fmt.Sprintf("%s/%s/%s", basePath, snap.Slug, e.name),
			methods:    []string{e.method},
			upstream:   upstream(e.streaming),
			labels:     labels,
			rewriteURI: fmt.Sprintf("/topics/%s/%s", snap.Slug, e.name),
			plugins:    userPlugins,
			enableWS:   e.ws,
		})
		if err != nil {
			return nil, fmt.Errorf("creating the %s route: %w", e.name, err)
		}
		routeIDs = append(routeIDs, routeID)
	}
	return routeIDs, nil
}

type routeCreateParams struct {
	name       string
	uri        string
	methods    []string
	upstream   map[string]interface{}
	labels     map[string]string
	rewriteURI string
	plugins    map[string]interface{}
	enableWS   bool
}

const (
	// EventGatewayKeyHeader carries the key the Event Gateway requires on
	// every request; only the routes below set it.
	EventGatewayKeyHeader = "X-Fuseone-Event-Gateway-Key"
	// eventGatewayKeyRef is resolved by fuseone-gw from its environment, so
	// the key is never stored in the configuration.
	eventGatewayKeyRef = "$ENV://FUSEONE_EVENT_GATEWAY_KEY"
)

func (d *EventApiDeployer) createRoute(ctx context.Context, client *APISIXClient, p routeCreateParams) (string, error) {
	data, err := json.Marshal(buildEventAPIRoute(p))
	if err != nil {
		return "", err
	}
	respBody, err := client.Create(ctx, "routes", data)
	if err != nil {
		return "", err
	}
	id := extractID(respBody)
	if id == "" {
		return "", fmt.Errorf("the gateway returned no route id")
	}
	return id, nil
}

// buildEventAPIRoute is the route of one Event API endpoint. Its
// proxy-rewrite, which replaces any of the Event API's own, maps the public
// path to the Event Gateway's and adds the key. fuseone-gw sets the
// consumer header itself after authentication.
func buildEventAPIRoute(p routeCreateParams) map[string]interface{} {
	plugins := copyPlugins(p.plugins)
	plugins["proxy-rewrite"] = map[string]interface{}{
		"uri": p.rewriteURI,
		"headers": map[string]interface{}{
			"set": map[string]string{EventGatewayKeyHeader: eventGatewayKeyRef},
		},
	}

	route := map[string]interface{}{
		"name":     p.name,
		"uri":      p.uri,
		"methods":  p.methods,
		"upstream": p.upstream,
		"labels":   p.labels,
		"plugins":  plugins,
		"status":   1,
	}
	if p.enableWS {
		route["enable_websocket"] = true
	}
	return route
}

func copyPlugins(src map[string]interface{}) map[string]interface{} {
	dst := make(map[string]interface{}, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
