// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/fuseone/api-gateway/internal/jsonvalue"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// What keeps an API from adhering to plans in an environment, or from being
// deployed there once it adhered.
const (
	// The environment's offline window was not accepted.
	BlockOfflineWindow = "offline_window"
	// Legacy dependencies of the API: portal plans, open subscriptions,
	// consumers bound to its service.
	BlockLegacyPortalPlans   = "legacy_portal_plans"
	BlockLegacySubscriptions = "legacy_subscriptions"
	BlockBoundConsumers      = "bound_consumers"
	// More than one published keyless plan.
	BlockKeyless = "keyless_plans"
	// In the configuration a route of the API runs with: authentication
	// other than the plan's, a write to the key or the consumer's identity
	// headers, a shared cache, a local reply ahead of the plan's decision.
	BlockCompetingAuth = "competing_authentication"
	BlockIdentityWrite = "identity_write"
	BlockSharedCache   = "shared_cache"
	BlockLocalReply    = "local_reply"
	// A route of another API, or of none, that the gateway's router could
	// select for a call of the API: a path equal, broader or narrower, with
	// hosts and methods in common, whatever its priority.
	BlockOverlappingRoute = "overlapping_route"
	// A route that reaches the API's service without the binding its
	// publication writes: it would serve the API without plans.
	BlockUnboundRoute = "unbound_route"
	// Once the API adhered, a change that leaves the stored form of one of
	// its routes (PlanStub) matching other than the route, such as new
	// hosts on its service: they change with the API's publication.
	BlockRouteMatch = "route_match"
)

// ErrAdhesionRefused: the API cannot adhere, or be deployed in plans mode,
// as it is. The error is an *AdhesionRefusedError.
var ErrAdhesionRefused = errors.New("the API cannot be protected by its plans as it is")

// AdhesionBlocker is one reason, and where it was found: a kind and an id,
// with the plugin when there is one. Never a setting's value.
type AdhesionBlocker struct {
	Code     string `json:"code"`
	Resource string `json:"resource"`
}

// AdhesionRefusedError lists every blocker found.
type AdhesionRefusedError struct {
	Blockers []AdhesionBlocker
}

func (e *AdhesionRefusedError) Error() string {
	parts := make([]string, 0, len(e.Blockers))
	for _, b := range e.Blockers {
		parts = append(parts, b.Code+" ("+b.Resource+")")
	}
	return ErrAdhesionRefused.Error() + ": " + strings.Join(parts, ", ")
}

func (e *AdhesionRefusedError) Unwrap() error { return ErrAdhesionRefused }

// ErrRouteOverlap: a change would leave a route that the gateway could
// select for a call of an API protected by plans, in place of the API's
// own. The error is a *RouteOverlapError.
var ErrRouteOverlap = errors.New("a route overlaps a route of an API protected by plans")

// RouteOverlapError names each overlapping route.
type RouteOverlapError struct {
	Blockers []AdhesionBlocker
}

func (e *RouteOverlapError) Error() string {
	parts := make([]string, 0, len(e.Blockers))
	for _, b := range e.Blockers {
		parts = append(parts, b.Resource)
	}
	return ErrRouteOverlap.Error() + ": " + strings.Join(parts, ", ")
}

func (e *RouteOverlapError) Unwrap() error { return ErrRouteOverlap }

// The key header of P1 and the identity headers the gateway sets from the
// selected subscription.
var planIdentityHeaders = []string{"apikey", "x-consumer-username", "x-credential-identifier", "x-consumer-custom-id"}

var (
	// Plugins that can write any header, the identity's included.
	planIdentityWriters = []string{"script", "http-callout"}
	planSharedCaches    = []string{"proxy-cache", "graphql-proxy-cache", "ai-cache"}
	// Plugins that answer in place of the upstream.
	planLocalReplies = []string{"mocking", "redirect", "public-api", "ai-proxy", "ai-proxy-multi", "api-composition"}
)

// classifyPlugin is the blocker a plugin is in a plans-mode route's
// configuration, or "". Controls that only refuse (limits, restrictions,
// validation) and CORS stay.
func classifyPlugin(name string, conf json.RawMessage) string {
	switch {
	case slices.Contains(planAuthPolicies, name):
		return BlockCompetingAuth
	case slices.Contains(planIdentityWriters, name):
		return BlockIdentityWrite
	case slices.Contains(planSharedCaches, name):
		return BlockSharedCache
	case slices.Contains(planLocalReplies, name):
		return BlockLocalReply
	}
	var c map[string]json.RawMessage
	_ = json.Unmarshal(conf, &c)
	switch name {
	case "fault-injection":
		if _, abort := c["abort"]; abort {
			return BlockLocalReply
		}
	case "proxy-rewrite":
		for _, h := range rewrittenHeaders(c["headers"]) {
			if slices.Contains(planIdentityHeaders, strings.ToLower(h)) {
				return BlockIdentityWrite
			}
		}
	}
	return ""
}

// rewrittenHeaders names the headers a proxy-rewrite changes, in either of
// its shapes: set/add/remove, or a flat map of names to values.
func rewrittenHeaders(raw json.RawMessage) []string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	var out []string
	for k, v := range m {
		switch k {
		case "set", "add":
			var named map[string]json.RawMessage
			if json.Unmarshal(v, &named) == nil {
				for n := range named {
					out = append(out, n)
				}
				continue
			}
		case "remove":
			var names []string
			if json.Unmarshal(v, &names) == nil {
				out = append(out, names...)
				continue
			}
		}
		out = append(out, k)
	}
	return out
}

type adhesionRoute struct {
	ID             string            `json:"id"`
	URI            string            `json:"uri"`
	URIs           []string          `json:"uris"`
	Host           string            `json:"host"`
	Hosts          []string          `json:"hosts"`
	Methods        []string          `json:"methods"`
	ServiceID      string            `json:"service_id"`
	PluginConfigID string            `json:"plugin_config_id"`
	Labels         map[string]string `json:"labels"`
	PlanBinding    *struct {
		APIID uuid.UUID `json:"api_id"`
	} `json:"plan_binding"`
	Plugins map[string]json.RawMessage `json:"plugins"`
}

func (r adhesionRoute) uris() []string {
	if len(r.URIs) > 0 {
		return r.URIs
	}
	if r.URI != "" {
		return []string{r.URI}
	}
	return nil
}

func (r adhesionRoute) hosts() []string {
	if len(r.Hosts) > 0 {
		return r.Hosts
	}
	if r.Host != "" {
		return []string{r.Host}
	}
	return nil
}

// overlap: either side unrestricted, or some pair matches.
func overlap(a, b []string, match func(x, y string) bool) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	for _, x := range a {
		for _, y := range b {
			if match(x, y) {
				return true
			}
		}
	}
	return false
}

// hostMatches: some host matches both patterns, as the router reads them:
// a pattern starting with '*' matches a longer host ending with the rest
// ('*' alone, any host), any other one host, case aside.
func hostMatches(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	sa, wa := strings.CutPrefix(a, "*")
	sb, wb := strings.CutPrefix(b, "*")
	switch {
	case wa && wb:
		return strings.HasSuffix(sa, sb) || strings.HasSuffix(sb, sa)
	case wa:
		return len(b) > len(sa) && strings.HasSuffix(b, sa)
	case wb:
		return len(a) > len(sb) && strings.HasSuffix(a, sb)
	}
	return a == b
}

type pluginHolder struct {
	Plugins map[string]json.RawMessage `json:"plugins"`
}

// verifyAdhesion is the one check of the API whose service is serviceID in
// the environment v reads: for its adhesion (newAPI: it had no deployment
// there) and for each of its deployments in plans mode.
//
// newAPI no longer changes the check: an API deployed there before its
// adhesion is refused an overlap as a new one is.
func verifyAdhesion(v repository.AdhesionView, serviceID string, newAPI bool) []AdhesionBlocker {
	_ = newAPI
	return verifyAPIIn(v, serviceID, false, parseRoutes(v))
}

// verifyAdhered is verifyAdhesion for an API that adhered, after a write
// outside its publication: every route of the API is bound, and each
// stored stub still matches as its route does.
func verifyAdhered(v repository.AdhesionView, serviceID string) []AdhesionBlocker {
	return verifyAdheredIn(v, serviceID, parseRoutes(v))
}

// verifyAdheredIn is verifyAdhered with the environment's routes parsed
// once for every API checked in the same view.
func verifyAdheredIn(v repository.AdhesionView, serviceID string, env *envRoutes) []AdhesionBlocker {
	out := verifyAPIIn(v, serviceID, true, env)
	seen := map[AdhesionBlocker]bool{}
	for _, b := range out {
		seen[b] = true
	}
	for _, id := range slices.Sorted(maps.Keys(v.Stubs)) {
		real := v.Resources["routes"][id]
		var r struct {
			ServiceID   string `json:"service_id"`
			PlanBinding *struct {
				APIID uuid.UUID `json:"api_id"`
			} `json:"plan_binding"`
		}
		if json.Unmarshal(real, &r) != nil || r.PlanBinding == nil || r.PlanBinding.APIID != v.API {
			continue
		}
		var svc json.RawMessage
		if r.ServiceID != "" {
			svc = v.Resources["services"][r.ServiceID]
		}
		want, err := repository.PlanStub(real, svc)
		if err != nil || !sameJSONValue(want, v.Stubs[id]) {
			b := AdhesionBlocker{Code: BlockRouteMatch, Resource: "routes/" + id}
			if !seen[b] {
				seen[b] = true
				out = append(out, b)
			}
		}
	}
	return out
}

func sameJSONValue(a, b json.RawMessage) bool {
	var x, y any
	if jsonvalue.Decode(a, &x) != nil || jsonvalue.Decode(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// envRoutes are the routes of a view, parsed and indexed once.
type envRoutes struct {
	// by id
	routes []adhesionRoute
	index  *overlapIndex
}

func parseRoutes(v repository.AdhesionView) *envRoutes {
	ids := slices.Sorted(maps.Keys(v.Resources["routes"]))
	e := &envRoutes{routes: make([]adhesionRoute, 0, len(ids))}
	for _, id := range ids {
		var r adhesionRoute
		if json.Unmarshal(v.Resources["routes"][id], &r) != nil {
			continue
		}
		r.ID = id
		e.routes = append(e.routes, r)
	}
	shapes := make([]routeShape, len(e.routes))
	for i, r := range e.routes {
		shapes[i] = shapeOf(r, v.Resources["services"])
	}
	e.index = newOverlapIndex(shapes)
	return e
}

func verifyAPI(v repository.AdhesionView, serviceID string, settled bool) []AdhesionBlocker {
	return verifyAPIIn(v, serviceID, settled, parseRoutes(v))
}

func verifyAPIIn(v repository.AdhesionView, serviceID string, settled bool, env *envRoutes) []AdhesionBlocker {
	var out []AdhesionBlocker
	seen := map[AdhesionBlocker]bool{}
	add := func(code, resource string) {
		b := AdhesionBlocker{Code: code, Resource: resource}
		if !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	if !v.WindowAccepted {
		add(BlockOfflineWindow, "environment")
	}
	if v.LegacyPortalPlans > 0 {
		add(BlockLegacyPortalPlans, "api_plans")
	}
	if v.OpenSubscriptions > 0 {
		add(BlockLegacySubscriptions, "subscriptions")
	}
	if v.PublishedKeyless > 1 {
		add(BlockKeyless, "plans")
	}
	sorted := func(kind string) []string {
		ids := make([]string, 0, len(v.Resources[kind]))
		for id := range v.Resources[kind] {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		return ids
	}
	for _, id := range sorted("consumers") {
		var c struct {
			Labels map[string]string `json:"labels"`
		}
		if json.Unmarshal(v.Resources["consumers"][id], &c) == nil && serviceID != "" &&
			c.Labels["_fuseone_service"] == serviceID {
			add(BlockBoundConsumers, "consumers/"+id)
		}
	}
	check := func(where string, plugins map[string]json.RawMessage) {
		for _, name := range slices.Sorted(maps.Keys(plugins)) {
			if code := classifyPlugin(name, plugins[name]); code != "" {
				add(code, where+": "+name)
			}
		}
	}
	holder := func(kind, id string) (pluginHolder, bool) {
		var h pluginHolder
		raw, ok := v.Resources[kind][id]
		return h, ok && json.Unmarshal(raw, &h) == nil
	}
	var own []int
	mine := map[int]bool{}
	for i, r := range env.routes {
		boundHere := r.PlanBinding != nil && v.API != uuid.Nil && r.PlanBinding.APIID == v.API
		if boundHere || (serviceID != "" && (r.Labels["_fuseone_api"] == serviceID || r.ServiceID == serviceID)) {
			own = append(own, i)
			mine[i] = true
		}
	}
	for _, i := range own {
		r := env.routes[i]
		// The deployment's own routes are labelled: its publication binds
		// them. Once adhered, every route of the API is bound.
		bound := r.PlanBinding != nil && r.PlanBinding.APIID == v.API
		if !bound && (settled || r.Labels["_fuseone_api"] != serviceID) {
			add(BlockUnboundRoute, "routes/"+r.ID)
		}
		check("routes/"+r.ID, r.Plugins)
		if r.PluginConfigID != "" {
			pc, ok := holder("plugin_configs", r.PluginConfigID)
			if !ok {
				// Nothing known of what it would run: it may authenticate.
				add(BlockCompetingAuth, "plugin_configs/"+r.PluginConfigID+": not found")
			}
			check("plugin_configs/"+r.PluginConfigID, pc.Plugins)
		}
	}
	if svc, ok := holder("services", serviceID); ok {
		check("services/"+serviceID, svc.Plugins)
	}
	// Every global rule runs; a platform flow may apply to any route.
	for _, kind := range []string{"global_rules", "platform_flows"} {
		for _, id := range sorted(kind) {
			h, _ := holder(kind, id)
			check(kind+"/"+id, h.Plugins)
		}
	}
	// Whether the API is new there or was deployed before, and whoever
	// wrote the other route: the router could pick it for the API's calls.
	hit := map[int]bool{}
	for _, i := range own {
		for _, j := range env.index.meeting(env.index.shapes[i]) {
			if !mine[j] {
				hit[j] = true
			}
		}
	}
	for _, j := range slices.Sorted(maps.Keys(hit)) {
		add(BlockOverlappingRoute, "routes/"+env.routes[j].ID)
	}
	return out
}

// adhesionKey marks a deployment that records the API's adhesion.
type adhesionKey struct{}

// Adhere deploys the API's editable definition to env in plans mode and
// records its adhesion there, in one publication: the deployment first,
// then the mark. Nothing is written when the check refuses it or a step
// fails. Adhering again redeploys in plans mode.
func (s *ApiDefinitionService) Adhere(ctx context.Context, id, env uuid.UUID, by *uuid.UUID) (*model.ApiDefinition, error) {
	if s.deployRepo == nil || env == uuid.Nil {
		return nil, fmt.Errorf("an adhesion names its environment")
	}
	return s.deploy(context.WithValue(ctx, adhesionKey{}, true), id, env, by, nil, nil)
}

// plansMode reports, in the publication, whether this deployment of api is
// in plans mode, and whether it also records the adhesion.
func (s *ApiDefinitionService) plansMode(ctx context.Context, api, env uuid.UUID) (plans, adhering bool, err error) {
	if s.deployRepo == nil || env == uuid.Nil {
		return false, false, nil
	}
	if ctx.Value(adhesionKey{}) == true {
		if err := s.deployRepo.LockAdhesion(ctx, api, env); err != nil {
			return false, false, err
		}
	}
	adhered, err := s.deployRepo.Adhered(ctx, api, env)
	if err != nil {
		return false, false, fmt.Errorf("reading the API's adhesion: %w", err)
	}
	adhering = !adhered && ctx.Value(adhesionKey{}) == true
	// The activation (the offline window, the environment's first
	// adhesion) is written by the publication after it took the plans'
	// rows: see publish.
	return adhered || adhering, adhering, nil
}

// checkPlansMode runs the adhesion check on what the publication wrote.
func (s *ApiDefinitionService) checkPlansMode(ctx context.Context, api, env uuid.UUID, serviceID string, newAPI bool) error {
	v, err := s.deployRepo.AdhesionView(ctx, api, env)
	if err != nil {
		return err
	}
	if blockers := verifyAdhesion(v, serviceID, newAPI); len(blockers) > 0 {
		return &AdhesionRefusedError{Blockers: blockers}
	}
	return nil
}

// CheckAdheredAPIs is the gateway store's change guard: a change made
// outside a publication, in the environment as it would commit, passes
// the check of every API that adhered there.
func (s *ApiDefinitionService) CheckAdheredAPIs(ctx context.Context, tx pgx.Tx, env uuid.UUID) error {
	return s.checkAdhered(ctx, tx, env, false)
}

// CheckPublishedOverlaps is the publications' guard: whatever API a
// publication deploys, removes or rolls back, no route is left that the
// router could select for a call of an API that adhered there. The API a
// publication deploys in plans mode was checked in full by checkPlansMode.
func (s *ApiDefinitionService) CheckPublishedOverlaps(ctx context.Context, tx pgx.Tx, env uuid.UUID) error {
	return s.checkAdhered(ctx, tx, env, true)
}

// checkAdhered checks, in tx, the APIs that adhered in env: every blocker
// of verifyAdhered, or only the overlaps. An overlap already there before
// the change, in what is committed, does not refuse a change that removes
// some overlap and adds none: that is how it is resolved. Any other change
// is refused while it lasts.
func (s *ApiDefinitionService) checkAdhered(ctx context.Context, tx pgx.Tx, env uuid.UUID, overlapsOnly bool) error {
	blockers, err := adheredBlockers(ctx, tx, env, overlapsOnly)
	if err != nil || len(blockers) == 0 {
		return err
	}
	var overlaps, rest []AdhesionBlocker
	for _, b := range blockers {
		if b.Code == BlockOverlappingRoute {
			overlaps = append(overlaps, b)
		} else {
			rest = append(rest, b)
		}
	}
	if len(rest) > 0 {
		return &AdhesionRefusedError{Blockers: blockers}
	}
	if s.deployRepo != nil {
		// What is committed is the environment before the change: the
		// change holds the environment's revision lock, which every
		// writer of it takes.
		before, err := adheredBlockers(ctx, s.deployRepo.Querier(), env, true)
		if err != nil {
			return err
		}
		was := map[AdhesionBlocker]bool{}
		for _, b := range before {
			was[b] = true
		}
		if len(overlaps) < len(before) && !slices.ContainsFunc(overlaps, func(b AdhesionBlocker) bool { return !was[b] }) {
			return nil
		}
	}
	return &RouteOverlapError{Blockers: overlaps}
}

// adheredBlockers are the blockers of the APIs that adhered in env, read
// through q, in one read of the environment.
func adheredBlockers(ctx context.Context, q repository.AdhesionQuerier, env uuid.UUID, overlapsOnly bool) ([]AdhesionBlocker, error) {
	adhered, err := repository.AdheredAPIsIn(ctx, q, env)
	if err != nil || len(adhered) == 0 {
		return nil, err
	}
	ids := make([]uuid.UUID, len(adhered))
	for i, a := range adhered {
		ids[i] = a.API
	}
	views, err := repository.AdhesionViewsIn(ctx, q, env, ids)
	if err != nil {
		return nil, err
	}
	// The views share the environment's resources: parsed once.
	routes := parseRoutes(views[0])
	var blockers []AdhesionBlocker
	seen := map[AdhesionBlocker]bool{}
	for i, a := range adhered {
		for _, b := range verifyAdheredIn(views[i], a.ServiceID, routes) {
			if (!overlapsOnly || b.Code == BlockOverlappingRoute) && !seen[b] {
				seen[b] = true
				blockers = append(blockers, b)
			}
		}
	}
	return blockers, nil
}
