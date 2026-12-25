// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

// platformFlowKind is the gateway resource kind of platform flows.
const platformFlowKind = "platform_flows"

// FlowStore keeps gateway resources in Postgres (GatewayConfigRepository).
type FlowStore interface {
	List(ctx context.Context, env uuid.UUID, kind string) ([]json.RawMessage, error)
	Get(ctx context.Context, env uuid.UUID, kind, id string) (json.RawMessage, bool, error)
	Put(ctx context.Context, env uuid.UUID, kind, id string, value json.RawMessage) (int64, error)
	// Insert stores a new resource, repository.ErrExists if the id is in use.
	Insert(ctx context.Context, env uuid.UUID, kind, id string, value json.RawMessage) (int64, error)
	Delete(ctx context.Context, env uuid.UUID, kind, id string) (int64, error)
	// Write makes a change checked against the other resources under the
	// environment's lock (repository.Write).
	Write(ctx context.Context, env uuid.UUID, w repository.Write) (int64, error)
}

// refusal is a change the other resources do not allow: the request's
// fault (status), not the store's.
type refusal struct {
	status int
	code   string
	msg    string
}

func (r *refusal) Error() string { return r.msg }

func invalid(format string, args ...any) error {
	return &refusal{http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf(format, args...)}
}

// Auditor records who changed what (middleware.AuditLogger).
type Auditor interface {
	LogSuccess(c *gin.Context, action, resourceType string, resourceID *string, details string)
	LogError(c *gin.Context, action, resourceType string, resourceID *string, details string, errMsg string)
}

// GatewayOnlyHandler manages a resource only fuseone-gw has (platform
// flows, WAF profiles): kept in the control plane's store, never written to
// APISIX.
type GatewayOnlyHandler struct {
	store FlowStore
	// envOf resolves the request's environment (uuid.Nil: the default one).
	envOf func(context.Context, uuid.UUID) (uuid.UUID, error)
	audit Auditor
	// kind is the resource kind; noun names one resource in messages.
	kind, noun string
	// validate checks a resource's fields; it returns it with its id set.
	validate func(id string, body []byte) (json.RawMessage, error)
	// conflict, when set, checks a resource against the others stored,
	// with the write: a *refusal, or the store's error.
	conflict func(list repository.Lister, id string, value json.RawMessage) error
	// inUse, when set, tells why a resource cannot be deleted (with the
	// delete, as conflict).
	inUse func(list repository.Lister, id string) (string, error)
	// readOnly, when set, tells why a resource cannot be written nor
	// deleted here ("" when it can).
	readOnly func(id string) string
}

// PlatformFlowHandler manages platform flows: policies fuseone-gw runs on
// every matching route, before or after the route's own plugins.
type PlatformFlowHandler = GatewayOnlyHandler

func NewPlatformFlowHandler(store FlowStore, envOf func(context.Context, uuid.UUID) (uuid.UUID, error), audit Auditor) *PlatformFlowHandler {
	return &GatewayOnlyHandler{store: store, envOf: envOf, audit: audit,
		kind: platformFlowKind, noun: "platform flow", validate: validateFlow,
		conflict: flowReferencesExist, readOnly: systemFlow}
}

// flowReferencesExist refuses a flow binding a WAF profile or a list that
// is not there.
func flowReferencesExist(list repository.Lister, id string, value json.RawMessage) error {
	if err := flowProfileExists(list, id, value); err != nil {
		return err
	}
	refs := service.ListReferences(value)
	if len(refs) == 0 {
		return nil
	}
	lists, err := list(listKind)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, raw := range lists {
		var l struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &l) == nil {
			have[l.ID] = true
		}
	}
	for _, ref := range refs {
		if !have[ref] {
			return invalid("list %s does not exist", ref)
		}
	}
	return nil
}

// flowProfileExists refuses a flow binding a WAF profile that is not there:
// fuseone-gw would answer its routes 503.
func flowProfileExists(list repository.Lister, _ string, value json.RawMessage) error {
	var flow struct {
		Plugins struct {
			Waf *struct {
				Profile string `json:"profile"`
			} `json:"waf"`
		} `json:"plugins"`
	}
	if json.Unmarshal(value, &flow) != nil || flow.Plugins.Waf == nil || flow.Plugins.Waf.Profile == "" {
		return nil
	}
	profiles, err := list(wafProfileKind)
	if err != nil {
		return err
	}
	for _, raw := range profiles {
		var p struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &p) == nil && p.ID == flow.Plugins.Waf.Profile {
			return nil
		}
	}
	return invalid("WAF profile %s does not exist", flow.Plugins.Waf.Profile)
}

// systemFlow refuses changes to the platform's own flow: its plugins follow
// the tracing settings (service.SystemPolicies).
func systemFlow(id string) string {
	if id == service.SystemFlowID {
		return "the platform's flow is managed by the platform: tracing is set in Settings"
	}
	return ""
}

// maxExactInt is the largest integer a JSON number keeps exactly (2^53 - 1).
const maxExactInt = 1<<53 - 1

var flowID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

var flowMethods = []string{"GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS", "CONNECT", "TRACE", "PURGE"}

// validateFlow checks a flow's fields; it returns the flow with its id set.
func validateFlow(id string, body []byte) (json.RawMessage, error) {
	if !flowID.MatchString(id) {
		return nil, fmt.Errorf("id must be 1-64 letters, digits, '.', '_' or '-'")
	}
	var flow map[string]any
	if err := json.Unmarshal(body, &flow); err != nil || flow == nil {
		return nil, fmt.Errorf("a flow is a JSON object")
	}
	strs := func(field string, ok func(string) bool) error {
		v, present := flow[field]
		if !present {
			return nil
		}
		list, isList := v.([]any)
		if !isList {
			return fmt.Errorf("%s must be a list", field)
		}
		for _, item := range list {
			s, isStr := item.(string)
			if !isStr || !ok(s) {
				return fmt.Errorf("%s: invalid entry %v", field, item)
			}
		}
		return nil
	}
	if err := strs("uris", func(s string) bool { return strings.HasPrefix(s, "/") }); err != nil {
		return nil, err
	}
	if err := strs("hosts", func(s string) bool { return s != "" }); err != nil {
		return nil, err
	}
	if err := strs("methods", func(s string) bool { return slices.Contains(flowMethods, s) }); err != nil {
		return nil, err
	}
	// fuseone-gw reads the snapshot as a whole: a flow it cannot parse would
	// stop every later configuration (gateway/tests/contract).
	for _, field := range []string{"name", "desc"} {
		if v, ok := flow[field]; ok && v != nil {
			if _, isStr := v.(string); !isStr {
				return nil, fmt.Errorf("%s must be text", field)
			}
		}
	}
	if v, ok := flow["stage"]; ok && v != "pre" && v != "post" {
		return nil, fmt.Errorf(`stage must be "pre" or "post"`)
	}
	if v, ok := flow["status"]; ok && v != float64(0) && v != float64(1) {
		return nil, fmt.Errorf("status must be 0 or 1")
	}
	if v, ok := flow["priority"]; ok {
		n, isNum := v.(float64)
		if !isNum || n != math.Trunc(n) || math.Abs(n) > maxExactInt {
			return nil, fmt.Errorf("priority must be an integer")
		}
	}
	if v, ok := flow["vars"]; ok {
		if _, isList := v.([]any); !isList {
			return nil, fmt.Errorf("vars must be a list of expressions")
		}
	}
	switch flow["plugins"].(type) {
	case nil:
		flow["plugins"] = map[string]any{}
	case map[string]any:
	default:
		return nil, fmt.Errorf("plugins must be an object")
	}
	// only the platform marks its own flow
	delete(flow, "system")
	delete(flow, "source_global_rule")
	flow["id"] = id
	return json.Marshal(flow)
}

func (h *GatewayOnlyHandler) env(c *gin.Context) (uuid.UUID, bool) {
	env, err := h.envOf(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("ENVIRONMENT_ERROR", err.Error()))
		return uuid.Nil, false
	}
	return env, true
}

func (h *GatewayOnlyHandler) List(c *gin.Context) {
	env, ok := h.env(c)
	if !ok {
		return
	}
	list, err := h.store.List(c.Request.Context(), env, h.kind)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(gin.H{"list": list, "total": len(list)}))
}

func (h *GatewayOnlyHandler) Get(c *gin.Context) {
	env, ok := h.env(c)
	if !ok {
		return
	}
	value, found, err := h.store.Get(c.Request.Context(), env, h.kind, c.Param("id"))
	switch {
	case err != nil:
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
	case !found:
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", h.noun+" not found"))
	default:
		c.JSON(http.StatusOK, model.NewDataResponse(value))
	}
}

// refused answers 403 when the resource is read-only.
func (h *GatewayOnlyHandler) refused(c *gin.Context, id string) bool {
	if h.readOnly == nil {
		return false
	}
	why := h.readOnly(id)
	if why != "" {
		c.JSON(http.StatusForbidden, model.NewErrorResponse("READ_ONLY", why))
	}
	return why != ""
}

func (h *GatewayOnlyHandler) save(c *gin.Context, id, action string, status int) {
	if h.refused(c, id) {
		return
	}
	env, ok := h.env(c)
	if !ok {
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid request body"))
		return
	}
	value, err := h.validate(id, body)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("VALIDATION_ERROR", err.Error()))
		return
	}
	w := repository.Write{Kind: h.kind, ID: id, Value: value, Create: action == "CREATE"}
	if h.kind == platformFlowKind && !w.Create {
		// Preserve only the provenance recorded by the conversion.
		w.Prepare = func(r repository.Reader) (json.RawMessage, error) {
			old, ok, err := r.Get(h.kind, id)
			if err != nil || !ok {
				return value, err
			}
			var m struct {
				Rule string `json:"source_global_rule"`
			}
			if json.Unmarshal(old, &m) == nil && m.Rule != "" {
				var obj map[string]json.RawMessage
				if err := json.Unmarshal(value, &obj); err != nil {
					return nil, err
				}
				obj["source_global_rule"], _ = json.Marshal(m.Rule)
				return json.Marshal(obj)
			}
			return value, nil
		}
	}
	if h.conflict != nil {
		w.Check = func(list repository.Lister) error { return h.conflict(list, id, value) }
	}
	var refused *refusal
	if _, err := h.store.Write(c.Request.Context(), env, w); errors.Is(err, repository.ErrExists) {
		c.JSON(http.StatusConflict, model.NewErrorResponse("CONFLICT", "a "+h.noun+" with this id exists"))
		return
	} else if errors.As(err, &refused) {
		c.JSON(refused.status, model.NewErrorResponse(refused.code, refused.msg))
		return
	} else if err != nil {
		h.audit.LogError(c, action, h.kind, &id, auditSummary(value), auditError(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	h.audit.LogSuccess(c, action, h.kind, &id, auditSummary(value))
	c.JSON(status, model.NewDataResponse(value))
}

// Create stores a new resource under its "id", or a generated one.
func (h *GatewayOnlyHandler) Create(c *gin.Context) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid request body"))
		return
	}
	var given struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(body, &given)
	id := given.ID
	if id == "" {
		id = uuid.NewString()[:8]
	}
	c.Request.Body = io.NopCloser(strings.NewReader(string(body)))
	h.save(c, id, "CREATE", http.StatusCreated)
}

// Update stores the resource under the path's id.
func (h *GatewayOnlyHandler) Update(c *gin.Context) {
	h.save(c, c.Param("id"), "UPDATE", http.StatusOK)
}

func (h *GatewayOnlyHandler) Delete(c *gin.Context) {
	env, ok := h.env(c)
	if !ok {
		return
	}
	id := c.Param("id")
	if h.refused(c, id) {
		return
	}
	w := repository.Write{Kind: h.kind, ID: id, Delete: true}
	if h.inUse != nil {
		w.Check = func(list repository.Lister) error {
			why, err := h.inUse(list, id)
			if err == nil && why != "" {
				err = &refusal{http.StatusConflict, "IN_USE", why}
			}
			return err
		}
	}
	var refused *refusal
	if _, err := h.store.Write(c.Request.Context(), env, w); errors.As(err, &refused) {
		c.JSON(refused.status, model.NewErrorResponse(refused.code, refused.msg))
		return
	} else if err != nil {
		h.audit.LogError(c, "DELETE", h.kind, &id, "", auditError(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	h.audit.LogSuccess(c, "DELETE", h.kind, &id, "")
	c.JSON(http.StatusOK, model.NewDataResponse(gin.H{"deleted": id}))
}
