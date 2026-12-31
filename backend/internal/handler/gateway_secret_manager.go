// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/service"
)

// GatewaySecretManagerHandler manages the gateway's secret managers: the
// `secrets` resource (secrets/<type>/<name>) that resolves `$secret://`
// references in plugin settings and certificates. Written through the
// environment's Admin API client, so they are recorded for the control plane
// too. Credentials are write-only: they never go back to the browser.
type GatewaySecretManagerHandler struct {
	registry *service.APISIXClientRegistry
	audit    Auditor
}

func NewGatewaySecretManagerHandler(registry *service.APISIXClientRegistry, audit Auditor) *GatewaySecretManagerHandler {
	return &GatewaySecretManagerHandler{registry: registry, audit: audit}
}

// managerSecrets are the credential fields of each type, as paths: those
// the gateway-api seals in the database.
var managerSecrets = sealing.SecretCredentials

var managerName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// GatewaySecretManager is a secret manager as the console sees it.
type GatewaySecretManager struct {
	ID         string         `json:"id"` // <type>/<name>
	Type       string         `json:"type"`
	Name       string         `json:"name"`
	Desc       string         `json:"desc,omitempty"`
	Config     map[string]any `json:"config"`
	SecretsSet []string       `json:"secrets_set"`
}

// isReference tells a secret reference (not itself a secret) from a value.
func isReference(s string) bool { return sealing.IsReference(s) }

func lookup(m map[string]any, path []string) (any, bool) {
	var cur any = m
	for _, p := range path {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = obj[p]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func set(m map[string]any, path []string, v any) {
	for _, p := range path[:len(path)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			return
		}
		m = next
	}
	m[path[len(path)-1]] = v
}

func remove(m map[string]any, path []string) {
	for _, p := range path[:len(path)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			return
		}
		m = next
	}
	delete(m, path[len(path)-1])
}

// redacted is the manager stored in the gateway as the console may see it.
func redacted(id string, stored map[string]any) GatewaySecretManager {
	typ, name, _ := strings.Cut(id, "/")
	out := GatewaySecretManager{ID: id, Type: typ, Name: name, Config: map[string]any{}, SecretsSet: []string{}}
	raw, _ := json.Marshal(stored)
	_ = json.Unmarshal(raw, &out.Config) // a deep copy
	for _, k := range []string{"id", "create_time", "update_time"} {
		delete(out.Config, k)
	}
	if d, ok := out.Config["desc"].(string); ok {
		out.Desc = d
		delete(out.Config, "desc")
	}
	for _, path := range managerSecrets[typ] {
		v, ok := lookup(out.Config, path)
		if !ok {
			continue
		}
		if s, isStr := v.(string); isStr && isReference(s) {
			continue
		}
		remove(out.Config, path)
		out.SecretsSet = append(out.SecretsSet, strings.Join(path, "."))
	}
	return out
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return strings.TrimSpace(s)
}

// workloadIdentity is the auth_method of a manager whose data planes take
// their identity from where they run (AWS IRSA, ECS or instance role, GCP
// metadata server, Vault Kubernetes auth) instead of configured credentials.
const workloadIdentity = "workload_identity"

func usesWorkloadIdentity(conf map[string]any) bool {
	return conf["auth_method"] == workloadIdentity
}

func need(m map[string]any, keys ...string) error {
	for _, k := range keys {
		if str(m, k) == "" {
			return fmt.Errorf("%s is required", k)
		}
	}
	return nil
}

func validVaultURI(conf map[string]any) error {
	u, err := url.Parse(str(conf, "uri"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("uri must be an http(s) URL")
	}
	return nil
}

// validateManager checks the settings of a manager of type typ.
func validateManager(typ string, conf map[string]any) error {
	// The gateway and the console match this wire value exactly.
	switch conf["auth_method"] {
	case nil, "":
	case workloadIdentity:
		return validateWorkloadManager(typ, conf)
	default:
		return fmt.Errorf("auth_method must be %s, or left out to use credentials", workloadIdentity)
	}
	switch typ {
	case "vault":
		if err := need(conf, "uri", "prefix", "token"); err != nil {
			return err
		}
		return validVaultURI(conf)
	case "aws":
		return need(conf, "region", "access_key_id", "secret_access_key")
	case "gcp":
		// the service account is either carried or read by the gateway from a
		// file; with both, the gateway would use auth_config and ignore the file
		_, carried := conf["auth_config"]
		if str(conf, "auth_file") != "" {
			if carried {
				return fmt.Errorf("use either auth_config (the service account) or auth_file, not both")
			}
			return nil
		}
		auth, ok := conf["auth_config"].(map[string]any)
		if !ok {
			return fmt.Errorf("auth_config (the service account) or auth_file is required")
		}
		return need(auth, "client_email", "private_key", "project_id")
	}
	return nil
}

// validateWorkloadManager checks a manager with workload identity: it has
// what the data plane needs to sign in, and no credentials.
func validateWorkloadManager(typ string, conf map[string]any) error {
	for _, path := range managerSecrets[typ] {
		if _, has := lookup(conf, path); has {
			return fmt.Errorf("a manager with workload identity takes no credentials: remove %s", strings.Join(path, "."))
		}
	}
	switch typ {
	case "vault":
		// the role of Vault's Kubernetes auth method
		if err := need(conf, "uri", "prefix", "role"); err != nil {
			return err
		}
		return validVaultURI(conf)
	case "aws":
		if str(conf, "access_key_id") != "" {
			return fmt.Errorf("a manager with workload identity takes no credentials: remove access_key_id")
		}
		return need(conf, "region")
	case "gcp":
		for _, k := range []string{"auth_config", "auth_file"} {
			if _, has := conf[k]; has {
				return fmt.Errorf("a manager with workload identity takes no service account key: remove %s", k)
			}
		}
	}
	return nil
}

func (h *GatewaySecretManagerHandler) client(c *gin.Context) (*service.APISIXClient, bool) {
	client, err := h.registry.GetClient(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("ENVIRONMENT_ERROR", err.Error()))
		return nil, false
	}
	return client, true
}

// stored reads every manager of the gateway, by id.
func stored(c *gin.Context, client *service.APISIXClient) (map[string]map[string]any, error) {
	list, err := client.List(c.Request.Context(), "secrets")
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]any{}
	for _, node := range list.List {
		id := strings.TrimPrefix(node.Key, "/apisix/secrets/")
		var v map[string]any
		if json.Unmarshal(node.Value, &v) == nil && strings.Contains(id, "/") {
			out[id] = v
		}
	}
	return out, nil
}

func (h *GatewaySecretManagerHandler) List(c *gin.Context) {
	client, ok := h.client(c)
	if !ok {
		return
	}
	all, err := stored(c, client)
	if err != nil {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("GATEWAY_ERROR", err.Error()))
		return
	}
	out := make([]GatewaySecretManager, 0, len(all))
	for id, v := range all {
		out = append(out, redacted(id, v))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	c.JSON(http.StatusOK, model.NewDataResponse(out))
}

// Create adds secrets/<type>/<name>; 409 if it exists.
func (h *GatewaySecretManagerHandler) Create(c *gin.Context) { h.save(c, true) }

// Save creates or replaces secrets/<type>/<name>. Credentials left out (or
// empty) keep their stored values; those named in "clear" are removed.
func (h *GatewaySecretManagerHandler) Save(c *gin.Context) { h.save(c, false) }

func (h *GatewaySecretManagerHandler) save(c *gin.Context, create bool) {
	typ, name := c.Param("type"), c.Param("name")
	id := typ + "/" + name
	if _, known := managerSecrets[typ]; !known {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("VALIDATION_ERROR", "type must be vault, aws or gcp"))
		return
	}
	if !managerName.MatchString(name) {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("VALIDATION_ERROR", "the name must be 1-64 letters, digits, '.', '_' or '-'"))
		return
	}
	var req struct {
		Desc   string         `json:"desc"`
		Config map[string]any `json:"config"`
		// Credentials to remove, as dotted paths (session_token).
		Clear []string `json:"clear"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Config == nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("VALIDATION_ERROR", "expected {\"config\": {...}}"))
		return
	}
	cleared := map[string]bool{}
	for _, field := range req.Clear {
		known := false
		for _, path := range managerSecrets[typ] {
			known = known || strings.Join(path, ".") == field
		}
		if !known {
			c.JSON(http.StatusBadRequest, model.NewErrorResponse("VALIDATION_ERROR", field+" is not a credential of "+typ))
			return
		}
		cleared[field] = true
	}
	kept := func(path []string) bool { return !cleared[strings.Join(path, ".")] }
	client, ok := h.client(c)
	if !ok {
		return
	}
	conf := req.Config
	delete(conf, "id")
	for _, path := range managerSecrets[typ] {
		if v, has := lookup(conf, path); !has || v == "" || v == nil {
			remove(conf, path)
		}
	}
	if typ == "gcp" {
		if f, has := conf["auth_file"]; has && (f == nil || f == "") {
			delete(conf, "auth_file")
		}
	}
	if m, has := conf["auth_method"]; has && (m == nil || m == "") {
		delete(conf, "auth_method")
	}
	workload := usesWorkloadIdentity(conf)
	if workload && typ == "aws" && str(conf, "access_key_id") == "" {
		delete(conf, "access_key_id")
	}
	if create {
		all, err := stored(c, client)
		if err != nil {
			c.JSON(http.StatusBadGateway, model.NewErrorResponse("GATEWAY_ERROR", err.Error()))
			return
		}
		if _, found := all[id]; found {
			c.JSON(http.StatusConflict, model.NewErrorResponse("CONFLICT", "a "+typ+" secret manager named "+name+" exists"))
			return
		}
	}
	// keep the stored credentials the request left out
	// (with workload identity there are none to keep: they are dropped)
	if missing := !create && !workload && func() bool {
		for _, path := range managerSecrets[typ] {
			if _, has := lookup(conf, path); !has && kept(path) {
				return true
			}
		}
		return false
	}(); missing {
		all, err := stored(c, client)
		if err != nil {
			c.JSON(http.StatusBadGateway, model.NewErrorResponse("GATEWAY_ERROR", err.Error()))
			return
		}
		if prev, found := all[id]; found {
			for _, path := range managerSecrets[typ] {
				if _, has := lookup(conf, path); !has && kept(path) {
					if v, ok := lookup(prev, path); ok {
						set(conf, path, v)
					}
				}
			}
		}
	}
	if err := validateManager(typ, conf); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("VALIDATION_ERROR", err.Error()))
		return
	}
	if strings.TrimSpace(req.Desc) != "" {
		conf["desc"] = strings.TrimSpace(req.Desc)
	}
	body, _ := json.Marshal(conf)
	result, changed, err := client.WriteResource(c.Request.Context(), http.MethodPut, "secrets/"+typ, name, body)
	details := fmt.Sprintf(`{"type":%q,"name":%q}`, typ, name)
	action, status := "UPDATE", http.StatusOK
	if create {
		action, status = "CREATE", http.StatusCreated
	}
	if err != nil {
		h.audit.LogError(c, action, "secret_manager", &id, details, auditError(err))
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("GATEWAY_ERROR", err.Error()))
		return
	}
	if changed {
		h.audit.LogSuccess(c, action, "secret_manager", &id, details)
	}
	var node service.APISIXSingleResponse
	var saved map[string]any
	if json.Unmarshal(result, &node) != nil || json.Unmarshal(node.Value, &saved) != nil {
		saved = conf
	}
	c.JSON(status, model.NewDataResponse(redacted(id, saved)))
}

func (h *GatewaySecretManagerHandler) Delete(c *gin.Context) {
	typ, name := c.Param("type"), c.Param("name")
	id := typ + "/" + name
	if _, known := managerSecrets[typ]; !known || !managerName.MatchString(name) {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("VALIDATION_ERROR", "unknown secret manager"))
		return
	}
	client, ok := h.client(c)
	if !ok {
		return
	}
	if err := client.Delete(c.Request.Context(), "secrets/"+typ, name); err != nil {
		h.audit.LogError(c, "DELETE", "secret_manager", &id, "", auditError(err))
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("GATEWAY_ERROR", err.Error()))
		return
	}
	h.audit.LogSuccess(c, "DELETE", "secret_manager", &id, "")
	c.JSON(http.StatusOK, model.NewDataResponse(gin.H{"deleted": id}))
}
