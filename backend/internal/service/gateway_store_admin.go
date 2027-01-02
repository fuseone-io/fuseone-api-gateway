// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/jsonvalue"
	"github.com/fuseone/api-gateway/internal/pluginschemas"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// EngineFuseoneGW is every environment's engine (migration 000053): its
// configuration lives in Postgres, which the control plane streams to
// fuseone-gw.
const EngineFuseoneGW = "fuseone-gw"

// FuseoneGatewayPlugins are the plugins fuseone-gw builds (the plugin list
// of an environment on fuseone-gw). Tests check it against the gateway's
// source and its plugin schemas (pluginschemas).
var FuseoneGatewayPlugins = []string{
	"ai-aliyun-content-moderation", "ai-aws-content-moderation", "ai-cache", "ai-lakera-guard",
	"ai-prompt-decorator", "ai-prompt-guard", "ai-prompt-template", "ai-proxy", "ai-proxy-multi",
	"ai-rag", "ai-rate-limiting", "ai-request-rewrite", "api-breaker", "api-composition",
	"authz-keycloak", "basic-auth", "clickhouse-logger", "client-cert", "client-control",
	"client-ip-allowlist", "consumer-restriction", "cors", "csrf", "data-masking", "degraphql",
	"elasticsearch-logger", "fault-injection", "file-logger", "forward-auth", "fuseone-timing",
	"geoip-restriction", "graphql-allowlist", "graphql-complexity", "graphql-depth-limit",
	"graphql-introspection-guard", "graphql-proxy-cache", "grpc-transcode", "grpc-web", "gzip",
	"hmac-auth", "hmac-signature", "http-callout", "http-logger", "ip-restriction", "jwt-auth",
	"kafka-logger", "key-auth", "ldap-auth", "limit-conn", "limit-count", "limit-req", "mocking",
	"oidc-jwt", "opa", "openid-connect", "opentelemetry", "prometheus", "proxy-cache",
	"proxy-mirror", "proxy-rewrite", "public-api", "real-ip", "redirect", "referer-restriction",
	"request-id", "request-validation", "response-rewrite", "rest-to-soap", "rocketmq-logger",
	"script", "skywalking-logger", "sls-logger", "syslog", "tcp-logger", "threat-protection",
	"traffic-split", "ua-restriction", "udp-logger", "uri-blocker", "xml-json", "zipkin",
}

// AdminStore is an environment's configuration in Postgres
// (repository.GatewayConfigRepository).
type AdminStore interface {
	Entries(ctx context.Context, env uuid.UUID, kind string) ([]repository.Entry, error)
	Get(ctx context.Context, env uuid.UUID, kind, id string) (json.RawMessage, bool, error)
	Write(ctx context.Context, env uuid.UUID, w repository.Write) (int64, error)
	// Batch applies the writes of plan as one revision (global rules).
	Batch(ctx context.Context, env uuid.UUID, plan func(repository.BatchReader) ([]repository.Write, error)) (int64, error)
}

// storeBase is the address the client of a store environment sends to; the
// requests never leave the process.
const storeBase = "http://fuseone-gw.store"

// NewStoreAdminClient is the client of an environment on fuseone-gw: the
// Admin API requests it makes are answered from the environment's
// configuration in Postgres (see storeAdmin), so the callers of
// APISIXClient work unchanged and no APISIX is needed.
func NewStoreAdminClient(store AdminStore, env uuid.UUID, sealer *sealing.Sealer, logger *zap.Logger) *APISIXClient {
	return &APISIXClient{
		logger: logger,
		store:  newStoreAdmin(store, env, sealer),
	}
}

func newStoreAdmin(store AdminStore, env uuid.UUID, sealer *sealing.Sealer) *storeAdmin {
	return &storeAdmin{store: store, env: env, sealer: sealer, now: time.Now}
}

// refuseTransport answers what an environment on fuseone-gw cannot serve:
// requests to APISIX's Control API.
type refuseTransport struct{}

func (refuseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return reply(req, http.StatusNotImplemented, map[string]string{
		"error_msg": "not available on an environment on the FuseOne Gateway"}), nil
}

// storeAdmin answers APISIX Admin API requests (/apisix/admin/<kind>[/<id>],
// secrets/<manager>/<id>, plugins/list) on an environment's configuration,
// as APISIX does: ids given to new resources, create_time and update_time,
// PATCH as a merge, references that must exist and resources that cannot
// be deleted while used, certificate keys sealed and never read back.
// Plugin configurations are not checked here: the data planes check what
// they apply and report a revision they refuse.
type storeAdmin struct {
	store  AdminStore
	env    uuid.UUID
	sealer *sealing.Sealer
	now    func() time.Time
	// the environment's data planes, to tell the gateway's status by
	planes DataPlaneLister
	// where the Control API's upstream health comes from, if anywhere
	health HealthSource
}

type adminError struct {
	status int
	msg    string
}

func (e *adminError) Error() string { return e.msg }

func refuse(status int, format string, args ...any) error {
	return &adminError{status: status, msg: fmt.Sprintf(format, args...)}
}

func reply(req *http.Request, status int, body any) *http.Response {
	raw, _ := json.Marshal(body)
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        http.Header{"Content-Type": {"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(raw)),
		ContentLength: int64(len(raw)),
		Request:       req,
		Proto:         "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}
}

// RoundTrip answers one Admin API request.
func (a *storeAdmin) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if a.store == nil {
		return nil, errNoStore
	}
	path, ok := strings.CutPrefix(req.URL.Path, "/apisix/admin/")
	if !ok {
		return refuseTransport{}.RoundTrip(req)
	}
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
	}
	status, out, err := a.serve(req.Context(), req.Method, path, body)
	if err != nil {
		var ae *adminError
		if errors.As(err, &ae) {
			return reply(req, ae.status, map[string]string{"error_msg": ae.msg}), nil
		}
		if c := plansConflict(err); c != nil {
			return reply(req, http.StatusConflict, c), nil
		}
		return reply(req, http.StatusInternalServerError, map[string]string{"error_msg": err.Error()}), nil
	}
	resp := reply(req, status, out)
	if _, ok := out.(unchangedNode); ok {
		resp.Header.Set(unchangedHeader, "1")
	}
	return resp, nil
}

// storeConflict is the answer to a write refused to keep the plans of an
// API in force: a code the caller can act on and a message of ours, never
// the store's words.
type storeConflict struct {
	ErrorMsg  string            `json:"error_msg"`
	ErrorCode string            `json:"error_code"`
	Details   []AdhesionBlocker `json:"details,omitempty"`
}

// Refusals of the store's constraints of plans, by constraint.
var plansConstraints = map[string]storeConflict{
	"plan_binding_owned": {ErrorCode: "ROUTE_BOUND_TO_PLANS",
		ErrorMsg: "this route serves an API protected by plans: it changes with the API's deployment"},
	"plan_adhesion_dependencies": {ErrorCode: "PLANS_DEPENDENCY",
		ErrorMsg: "an API protected by plans in this environment is offered through its plans only"},
	"plan_writer_checked": {ErrorCode: "PLANS_WRITER",
		ErrorMsg: "APIs of this environment are protected by plans: this release cannot change its configuration"},
	"plan_snapshot_budget": {ErrorCode: repository.PlanSnapshotTooLargeCode,
		ErrorMsg: repository.ErrPlanSnapshotTooLarge.Error()},
}

// plansConflict is the conflict err is, nil if it is none.
func plansConflict(err error) *storeConflict {
	var overlap *RouteOverlapError
	if errors.As(err, &overlap) {
		return &storeConflict{ErrorMsg: ErrRouteOverlap.Error(), ErrorCode: "OVERLAPPING_ROUTE", Details: overlap.Blockers}
	}
	var refused *AdhesionRefusedError
	if errors.As(err, &refused) {
		return &storeConflict{ErrorMsg: ErrAdhesionRefused.Error(), ErrorCode: "ADHESION_REFUSED", Details: refused.Blockers}
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23514" {
		if c, ok := plansConstraints[pg.ConstraintName]; ok {
			return &c
		}
	}
	return nil
}

// target is the resource a path names: its kind as stored, the Admin API
// path of its collection, the stored id prefix (secrets: "<manager>/"), and
// the id when one is named.
type target struct {
	kind, collection, prefix, id string
}

func parseTarget(path string) (target, error) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	var t target
	switch {
	case segs[0] == "secrets" && len(segs) >= 2 && segs[1] != "" && len(segs) <= 3:
		t = target{kind: "secrets", collection: "secrets/" + segs[1], prefix: segs[1] + "/"}
		if len(segs) == 3 {
			t.id = segs[2]
		}
	case segs[0] != "secrets" && slices.Contains(repository.ConfigKinds, segs[0]) && len(segs) <= 2:
		t = target{kind: segs[0], collection: segs[0]}
		if len(segs) == 2 {
			t.id = segs[1]
		}
	default:
		return t, refuse(http.StatusNotFound, "resource not found: %s", path)
	}
	return t, nil
}

func (a *storeAdmin) serve(ctx context.Context, method, path string, body []byte) (int, any, error) {
	switch {
	case path == "plugins/list" && method == http.MethodGet:
		return http.StatusOK, FuseoneGatewayPlugins, nil
	case path == "plugins/reload" && method == http.MethodPut:
		return http.StatusOK, map[string]string{"message": "nothing to reload"}, nil
	case strings.HasPrefix(path, "schema/plugins/") && method == http.MethodGet:
		// as the gateway's build derives them: no data plane is asked
		name := strings.TrimPrefix(path, "schema/plugins/")
		if schema, ok := pluginschemas.Schema(name); ok {
			return http.StatusOK, schema, nil
		}
		return 0, nil, refuse(http.StatusNotFound, "plugin not found: %s", name)
	case strings.HasPrefix(path, "plugins/"):
		return 0, nil, refuse(http.StatusNotFound, "resource not found: %s", path)
	}
	t, err := parseTarget(path)
	if err != nil {
		return 0, nil, err
	}
	if t.kind == "global_rules" && method != http.MethodGet {
		return a.globalRule(ctx, method, t, body)
	}
	switch method {
	case http.MethodGet:
		if t.id == "" {
			return a.list(ctx, t)
		}
		v, found, err := a.store.Get(ctx, a.env, t.kind, t.prefix+t.id)
		if err != nil {
			return 0, nil, err
		}
		if !found {
			return 0, nil, refuse(http.StatusNotFound, "Key not found")
		}
		return http.StatusOK, node(t, t.id, v), nil
	case http.MethodPost:
		if t.id != "" {
			return 0, nil, refuse(http.StatusMethodNotAllowed, "POST names no id; use PUT")
		}
		return a.put(ctx, t, body, false, true)
	case http.MethodPut:
		return a.put(ctx, t, body, false, t.id == "")
	case http.MethodPatch:
		if t.id == "" {
			return 0, nil, refuse(http.StatusBadRequest, "PATCH needs an id")
		}
		return a.put(ctx, t, body, true, false)
	case http.MethodDelete:
		if t.id == "" {
			return 0, nil, refuse(http.StatusBadRequest, "DELETE needs an id")
		}
		return a.delete(ctx, t)
	}
	return 0, nil, refuse(http.StatusMethodNotAllowed, "method %s not allowed", method)
}

// Private to the in-process transport. The public response stays the
// same and the handler can skip the audit entry without a second read.
const unchangedHeader = "X-Fuseone-Store-Unchanged"

type unchangedNode map[string]any

// node is the Admin API's answer for one resource; certificate keys are
// never read back.
func node(t target, id string, v json.RawMessage) map[string]any {
	var value map[string]any
	_ = jsonvalue.Decode(v, &value)
	if t.kind == "ssls" {
		delete(value, "key")
		delete(value, "keys")
	}
	return map[string]any{"key": "/apisix/" + t.collection + "/" + id, "value": value}
}

func (a *storeAdmin) list(ctx context.Context, t target) (int, any, error) {
	entries, err := a.store.Entries(ctx, a.env, t.kind)
	if err != nil {
		return 0, nil, err
	}
	out := []any{}
	for _, e := range entries {
		short, ok := strings.CutPrefix(e.ID, t.prefix)
		if !ok || short == "" {
			continue
		}
		out = append(out, node(t, short, e.Value))
	}
	return http.StatusOK, map[string]any{"list": out, "total": len(out)}, nil
}

// newID is an id as APISIX gives new resources: 18 digits.
func newID() string {
	n, err := rand.Int(rand.Reader, big.NewInt(9e17))
	if err != nil {
		return fmt.Sprintf("%018d", time.Now().UnixNano()%1e18)
	}
	return fmt.Sprintf("%018d", n.Int64()+1e17)
}

// merge is an RFC 7396 merge patch of patch onto base.
func merge(base, patch any) any {
	p, ok := patch.(map[string]any)
	if !ok {
		return patch
	}
	b, ok := base.(map[string]any)
	if !ok {
		b = map[string]any{}
	}
	for k, v := range p {
		if v == nil {
			delete(b, k)
			continue
		}
		b[k] = merge(b[k], v)
	}
	return b
}

func (a *storeAdmin) put(ctx context.Context, t target, body []byte, patch, create bool) (int, any, error) {
	var sent map[string]any
	if err := jsonvalue.Decode(body, &sent); err != nil || sent == nil {
		return 0, nil, refuse(http.StatusBadRequest, "invalid request body: a JSON object is needed")
	}
	id := t.id
	if t.kind == "consumers" {
		name, _ := sent["username"].(string)
		switch {
		case patch:
		case name == "":
			return 0, nil, refuse(http.StatusBadRequest, "consumer username is required")
		case id == "":
			id = name
		case id != name:
			return 0, nil, refuse(http.StatusBadRequest, "wrong username: %s is not %s", name, id)
		}
	}
	if given, ok := sent["id"]; ok && !patch && id != "" && fmt.Sprint(given) != id && fmt.Sprint(given) != t.prefix+id {
		return 0, nil, refuse(http.StatusBadRequest, "wrong resource id: %v is not %s", given, id)
	}
	if id == "" {
		id = newID()
		if given, ok := sent["id"].(string); ok && given != "" {
			id = given
		}
	}
	stored := t.prefix + id
	var (
		raw       json.RawMessage
		found     bool
		unchanged bool
	)
	// read, merged and checked under the revision lock, so a write made
	// meanwhile is not lost; Create refuses an id in use rather than
	// replacing what is there
	prepare := func(r repository.Reader) (json.RawMessage, error) {
		previous, present, err := r.Get(t.kind, stored)
		if err != nil {
			return nil, err
		}
		found = present
		if patch && !found {
			return nil, refuse(http.StatusNotFound, "Key not found")
		}
		if t.kind == "consumers" {
			var before json.RawMessage
			if present {
				before = previous
			}
			if err := guardPortalConsumer(ctx, id, before, sent); err != nil {
				return nil, err
			}
		}
		var prev map[string]any
		_ = jsonvalue.Decode(previous, &prev)
		value := sent
		if patch {
			value, _ = merge(prev, sent).(map[string]any)
			if t.kind == "consumers" && value["username"] != id {
				return nil, refuse(http.StatusBadRequest, "wrong username: %v is not %s", value["username"], id)
			}
		}
		now := a.now().Unix()
		value["id"] = stored
		if t.kind != "secrets" {
			value["id"] = id
		}
		value["update_time"] = now
		if c, ok := prev["create_time"]; ok && found {
			value["create_time"] = c
		} else {
			value["create_time"] = now
		}
		if err := references(t.kind, value, r); err != nil {
			return nil, err
		}
		raw, err = json.Marshal(value)
		if err != nil {
			return nil, err
		}
		if err := listsExist(raw, r); err != nil {
			return nil, err
		}
		if t.kind == "ssls" {
			if raw, err = a.sealKeys(raw, body, previous); err != nil {
				return nil, err
			}
		}
		if t.kind == "secrets" && a.sealer != nil {
			// credentials are stored sealed; the control plane opens them
			if raw, err = a.sealer.SealSecretCredentials(stored, raw); err != nil {
				return nil, err
			}
		}
		// A write that changes nothing keeps what is stored, its
		// update_time and seals included: the revision does not move.
		unchanged = found && a.unchanged(previous, raw)
		if unchanged {
			raw = previous
		}
		return raw, nil
	}
	w := repository.Write{Kind: t.kind, ID: stored, Create: create, Prepare: prepare, KeepNumberScale: true}
	if _, err := a.store.Write(ctx, a.env, w); err != nil {
		if errors.Is(err, repository.ErrExists) {
			return 0, nil, refuse(http.StatusBadRequest, "%s %s exists", t.kind, id)
		}
		return 0, nil, err
	}
	status := http.StatusOK
	if !found {
		status = http.StatusCreated
	}
	result := node(t, id, raw)
	if unchanged {
		return status, unchangedNode(result), nil
	}
	return status, result, nil
}

// unchanged tells whether next stores what previous does, but for its
// update_time, with what is sealed in either compared opened: sealing the
// same key twice gives two seals.
func (a *storeAdmin) unchanged(previous, next json.RawMessage) bool {
	decode := func(raw json.RawMessage) (map[string]any, bool) {
		var m map[string]any
		err := jsonvalue.Decode(raw, &m)
		return m, err == nil && m != nil
	}
	p, okP := decode(previous)
	n, okN := decode(next)
	if !okP || !okN {
		return false
	}
	delete(p, "update_time")
	delete(n, "update_time")
	return reflect.DeepEqual(a.opened(p), a.opened(n))
}

// sealedValue is what a sealed string holds, kept apart from a plain
// string with the same text: a field sent in clear never equals a sealed one.
type sealedValue struct{ plain string }

// opened is v with each sealed string it holds opened; one that does not
// open stays as it was sealed, equal only to the same seal.
func (a *storeAdmin) opened(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = a.opened(e)
		}
	case []any:
		for i, e := range x {
			x[i] = a.opened(e)
		}
	case json.Number:
		return comparableNumber(x)
	case string:
		if a.sealer != nil && sealing.IsSealed(x) {
			if plain, err := a.sealer.Open(x); err == nil {
				return sealedValue{plain}
			}
		}
	}
	return v
}

// PostgreSQL jsonb expands exponents, keeps the fractional scale and
// drops the sign of zero. Compare that representation without expanding
// a client-supplied exponent into a potentially very long string.
type decimalKey struct {
	negative     bool
	digits       string
	power, scale int64
}

func comparableNumber(n json.Number) any {
	mantissa, negative := strings.CutPrefix(n.String(), "-")
	var exponent int64
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		e, err := strconv.ParseInt(mantissa[i+1:], 10, 32)
		if err != nil {
			return n
		}
		exponent = e
		mantissa = mantissa[:i]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	power := exponent - int64(len(fraction))
	scale := max(0, -power)
	if digits == "" {
		return decimalKey{scale: scale}
	}
	significant := strings.TrimRight(digits, "0")
	power += int64(len(digits) - len(significant))
	return decimalKey{negative, significant, power, scale}
}

// sealKeys keeps the certificate's private keys sealed, as the recorder
// does for APISIX environments; without a sealer they are not kept.
func (a *storeAdmin) sealKeys(value json.RawMessage, sent []byte, previous json.RawMessage) (json.RawMessage, error) {
	var m map[string]any
	if err := jsonvalue.Decode(value, &m); err != nil {
		return nil, err
	}
	delete(m, "key")
	delete(m, "keys")
	bare, err := json.Marshal(m)
	if err != nil || a.sealer == nil {
		return bare, err
	}
	return a.sealer.SealSSLKeys(bare, sent, previous)
}

// refs: the fields of each kind that name another resource.
var refs = map[string][][2]string{
	"routes":        {{"upstream_id", "upstreams"}, {"service_id", "services"}, {"plugin_config_id", "plugin_configs"}},
	"stream_routes": {{"upstream_id", "upstreams"}, {"service_id", "services"}},
	"services":      {{"upstream_id", "upstreams"}},
	"consumers":     {{"group_id", "consumer_groups"}},
}

// singular names a kind in the Admin API's messages.
func singular(kind string) string {
	return strings.ReplaceAll(strings.TrimSuffix(kind, "s"), "_", " ")
}

// references refuses a resource naming another that does not exist.
func references(kind string, value map[string]any, store repository.Reader) error {
	for _, r := range refs[kind] {
		want := value[r[0]]
		if want == nil || fmt.Sprint(want) == "" {
			continue
		}
		_, found, err := store.Get(r[1], fmt.Sprint(want))
		if err != nil {
			return err
		}
		if !found {
			return refuse(http.StatusBadRequest, "failed to fetch %s info by %s id [%v], response code: 404",
				singular(r[1]), singular(r[1]), want)
		}
	}
	return nil
}

func (a *storeAdmin) delete(ctx context.Context, t target) (int, any, error) {
	stored := t.prefix + t.id
	prepare := func(r repository.Reader) (json.RawMessage, error) {
		previous, found, err := r.Get(t.kind, stored)
		if err != nil || !found {
			if err == nil {
				err = refuse(http.StatusNotFound, "Key not found")
			}
			return nil, err
		}
		if t.kind == "consumers" {
			if err := guardPortalConsumer(ctx, t.id, previous, nil); err != nil {
				return nil, err
			}
		}
		for _, kind := range repository.ConfigKinds {
			for _, ref := range refs[kind] {
				if ref[1] != t.kind {
					continue
				}
				user, err := r.Referrer(kind, ref[0], t.id)
				if err != nil {
					return nil, err
				}
				if user != "" {
					return nil, refuse(http.StatusBadRequest, "can not delete this %s, %s [%s] is still using it now",
						singular(t.kind), singular(kind), user)
				}
			}
		}
		return nil, nil
	}
	w := repository.Write{Kind: t.kind, ID: stored, Delete: true, Prepare: prepare}
	if _, err := a.store.Write(ctx, a.env, w); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, map[string]string{"deleted": "1", "key": "/apisix/" + t.collection + "/" + t.id}, nil
}

// globalRule writes a global rule as what it is on the FuseOne Gateway: an
// unconditional pre flow (see ConvertGlobalRules), in one revision with the
// removal of any rule left under its id.
func (a *storeAdmin) globalRule(ctx context.Context, method string, t target, body []byte) (int, any, error) {
	if t.id == SystemGlobalRuleID {
		return 0, nil, refuse(http.StatusBadRequest,
			"the platform's policies are managed by the platform (tracing is set in Settings)")
	}
	switch method {
	case http.MethodPatch:
		return 0, nil, refuse(http.StatusBadRequest,
			"global policies are platform flows on the FuseOne Gateway: edit the flow %s", GlobalRuleFlowID(t.id))
	case http.MethodDelete:
		flow := GlobalRuleFlowID(t.id)
		found := false
		_, err := a.store.Batch(ctx, a.env, func(r repository.BatchReader) ([]repository.Write, error) {
			if t.id == "" {
				return nil, refuse(http.StatusBadRequest, "DELETE needs an id")
			}
			if err := checkFlowTarget(r, t.id, false); err != nil {
				return nil, err
			}
			_, isFlow, err := r.Get("platform_flows", flow)
			if err != nil {
				return nil, err
			}
			_, isRule, err := r.Get("global_rules", t.id)
			if err != nil {
				return nil, err
			}
			found = isFlow || isRule
			return []repository.Write{
				{Kind: "platform_flows", ID: flow, Delete: true},
				{Kind: "global_rules", ID: t.id, Delete: true},
			}, nil
		})
		if err != nil {
			return 0, nil, err
		}
		if !found {
			return 0, nil, refuse(http.StatusNotFound, "Key not found")
		}
		return http.StatusOK, map[string]string{"deleted": "1", "key": "/apisix/global_rules/" + t.id}, nil
	}
	var sent map[string]any
	if err := json.Unmarshal(body, &sent); err != nil || sent == nil {
		return 0, nil, refuse(http.StatusBadRequest, "invalid request body: a JSON object is needed")
	}
	id := t.id
	if id == "" {
		id = newID()
		if given, ok := sent["id"].(string); ok && given != "" {
			id = given
		}
	}
	if id == SystemGlobalRuleID {
		return 0, nil, refuse(http.StatusBadRequest,
			"the platform's policies are managed by the platform (tracing is set in Settings)")
	}
	flow, err := FlowFromGlobalRule(id, body)
	if err != nil {
		return 0, nil, refuse(http.StatusBadRequest, "%v", err)
	}
	if given, ok := sent["id"].(string); ok && given != "" && given != id {
		return 0, nil, refuse(http.StatusBadRequest, "wrong resource id")
	}
	if _, err := a.store.Batch(ctx, a.env, func(r repository.BatchReader) ([]repository.Write, error) {
		if err := listsExist(flow, r); err != nil {
			return nil, err
		}
		create := method == http.MethodPost || t.id == ""
		if err := checkFlowTarget(r, id, create); err != nil {
			return nil, err
		}
		if create {
			if _, found, err := r.Get("global_rules", id); err != nil {
				return nil, err
			} else if found {
				return nil, refuse(http.StatusConflict, "global rule %s exists", id)
			}
		}
		return []repository.Write{
			{Kind: "platform_flows", ID: GlobalRuleFlowID(id), Value: flow},
			{Kind: "global_rules", ID: id, Delete: true},
		}, nil
	}); err != nil {
		return 0, nil, err
	}
	sent["id"] = id
	status := http.StatusOK
	if t.id == "" {
		status = http.StatusCreated
	}
	return status, map[string]any{"key": "/apisix/global_rules/" + id, "value": sent}, nil
}

// errNoConsumer and errGroupChanged end setConsumerGroup's write without
// writing.
var (
	errNoConsumer   = errors.New("no such consumer")
	errGroupChanged = errors.New("the consumer's group changed meanwhile")
)

// consumerGroup is the stored consumer's group_id: found false when there
// is no such consumer.
func (a *storeAdmin) consumerGroup(ctx context.Context, username string) (group string, found bool, err error) {
	stored, found, err := a.store.Get(ctx, a.env, "consumers", username)
	if err != nil || !found {
		return "", found, err
	}
	var consumer map[string]any
	if err := json.Unmarshal(stored, &consumer); err != nil {
		return "", true, err
	}
	group, _ = consumer["group_id"].(string)
	return group, true, nil
}

// setConsumerGroup sets the consumer's group_id to group ("" removes it)
// when it is still expect: read, compared and written under the revision
// lock, so an edit or a deletion made meanwhile is not undone.
// errNoConsumer when the consumer is gone, errGroupChanged when its group
// is no longer expect.
func (a *storeAdmin) setConsumerGroup(ctx context.Context, username, expect, group string) error {
	prepare := func(r repository.Reader) (json.RawMessage, error) {
		stored, found, err := r.Get("consumers", username)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, errNoConsumer
		}
		var consumer map[string]any
		if err := json.Unmarshal(stored, &consumer); err != nil {
			return nil, err
		}
		if current, _ := consumer["group_id"].(string); current != expect {
			return nil, errGroupChanged
		}
		if group != "" {
			consumer["group_id"] = group
		} else {
			delete(consumer, "group_id")
		}
		consumer["update_time"] = a.now().Unix()
		if err := references("consumers", consumer, r); err != nil {
			return nil, err
		}
		return json.Marshal(consumer)
	}
	_, err := a.store.Write(ctx, a.env, repository.Write{Kind: "consumers", ID: username, Prepare: prepare})
	return err
}
