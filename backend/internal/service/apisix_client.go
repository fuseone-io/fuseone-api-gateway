// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

type APISIXClient struct {
	baseURL    string
	apiKey     string
	controlURL string
	httpClient *http.Client
	logger     *zap.Logger

	recorder ConfigRecorder
	envOf    func(context.Context) (uuid.UUID, bool)
	sealer   *sealing.Sealer

	// store answers the requests of an environment on fuseone-gw, in place
	// of APISIX (NewStoreAdminClient); storeFor picks it per request (the
	// fallback client follows the default environment's engine).
	store    *storeAdmin
	storeFor func(context.Context) *storeAdmin
}

// admin is the store answering this request, nil when APISIX does.
func (c *APISIXClient) admin(ctx context.Context) *storeAdmin {
	if c.store != nil {
		return c.store
	}
	if c.storeFor != nil {
		return c.storeFor(ctx)
	}
	return nil
}

// ConfigRecorder keeps a copy of the gateway configuration (Postgres, read by
// the control plane).
type ConfigRecorder interface {
	Put(ctx context.Context, env uuid.UUID, kind, id string, value json.RawMessage) (int64, error)
	Delete(ctx context.Context, env uuid.UUID, kind, id string) (int64, error)
	Get(ctx context.Context, env uuid.UUID, kind, id string) (json.RawMessage, bool, error)
}

// apisixRecorder records only while the environment is on APISIX, checked
// in the write's own transaction (GatewayConfigRepository.RecordAPISIXPut):
// a reply arriving after a switch to the FuseOne Gateway does not write the
// old engine's view into the store that now serves.
type apisixRecorder interface {
	RecordAPISIXPut(ctx context.Context, env uuid.UUID, kind, id string, value json.RawMessage) (bool, error)
	RecordAPISIXDelete(ctx context.Context, env uuid.UUID, kind, id string) (bool, error)
}

// recordValue writes value as the recorded kind/id of env.
func (c *APISIXClient) recordValue(ctx context.Context, env uuid.UUID, kind, id string, value json.RawMessage) error {
	if g, ok := c.recorder.(apisixRecorder); ok {
		recorded, err := g.RecordAPISIXPut(ctx, env, kind, id, value)
		if err == nil && !recorded {
			c.logger.Info("not recorded: the environment left APISIX", zap.String("kind", kind), zap.String("id", id))
		}
		return err
	}
	_, err := c.recorder.Put(ctx, env, kind, id, value)
	return err
}

func (c *APISIXClient) recordRemoval(ctx context.Context, env uuid.UUID, kind, id string) error {
	if g, ok := c.recorder.(apisixRecorder); ok {
		recorded, err := g.RecordAPISIXDelete(ctx, env, kind, id)
		if err == nil && !recorded {
			c.logger.Info("removal not recorded: the environment left APISIX", zap.String("kind", kind), zap.String("id", id))
		}
		return err
	}
	_, err := c.recorder.Delete(ctx, env, kind, id)
	return err
}

// SetSealer makes certificates recorded with their private keys, sealed:
// APISIX never returns them, so they are taken from the request. Without a
// sealer certificates are recorded without keys (data planes skip them).
func (c *APISIXClient) SetSealer(s *sealing.Sealer) { c.sealer = s }

// SetRecorder makes every successful write of a gateway resource also
// recorded, under the environment envOf gives (none: not recorded). The
// value recorded is the resource read back from APISIX, as the data planes
// read it today. A recording failure is logged, never returned: APISIX
// already holds the change.
func (c *APISIXClient) SetRecorder(rec ConfigRecorder, envOf func(context.Context) (uuid.UUID, bool)) {
	c.recorder = rec
	c.envOf = envOf
}

// recordable reports the recorded kind and id of an Admin API resource, if
// it is one (not stream_routes, credentials...). Secret managers live at
// secrets/<manager>/<id>: their id is <manager>/<id>.
func recordable(resource, id string) (string, string, bool) {
	if manager, ok := strings.CutPrefix(resource, "secrets/"); ok {
		if manager == "" || strings.Contains(manager, "/") {
			return "", "", false
		}
		return "secrets", manager + "/" + id, true
	}
	if resource == "secrets" || strings.Contains(resource, "/") || !slices.Contains(repository.ConfigKinds, resource) {
		return "", "", false
	}
	return resource, id, true
}

// recordPut records the resource `id` of `resource` after a successful write
// of `sent`.
func (c *APISIXClient) recordPut(ctx context.Context, resource, id string, sent json.RawMessage) {
	if id == "" {
		return
	}
	kind, recordedID, ok := recordable(resource, id)
	if !ok || c.recorder == nil || c.admin(ctx) != nil {
		return
	}
	env, ok := c.envOf(ctx)
	if !ok {
		return
	}
	body, err := c.Get(ctx, resource, id)
	if err == nil {
		var node APISIXSingleResponse
		if err = json.Unmarshal(body, &node); err == nil {
			value := node.Value
			if kind == "ssls" && c.sealer != nil {
				var previous json.RawMessage
				previous, _, err = c.recorder.Get(ctx, env, kind, recordedID)
				if err == nil {
					value, err = c.sealer.SealSSLKeys(value, sent, previous)
				}
			}
			if kind == "secrets" && c.sealer != nil && err == nil {
				value, err = c.sealer.SealSecretCredentials(recordedID, value)
			}
			if err == nil {
				err = c.recordValue(ctx, env, kind, recordedID, value)
			}
		}
	}
	if err != nil {
		c.logger.Error("recording gateway config failed",
			zap.String("kind", kind), zap.String("id", recordedID), zap.Error(err))
	}
}

func (c *APISIXClient) recordDelete(ctx context.Context, resource, id string) {
	kind, recordedID, ok := recordable(resource, id)
	if !ok || c.recorder == nil || c.admin(ctx) != nil {
		return
	}
	env, ok := c.envOf(ctx)
	if !ok {
		return
	}
	if err := c.recordRemoval(ctx, env, kind, recordedID); err != nil {
		c.logger.Error("recording gateway config deletion failed",
			zap.String("kind", kind), zap.String("id", recordedID), zap.Error(err))
	}
}

// idFromKey is the last segment of an Admin API key (/apisix/routes/1 -> 1).
func idFromKey(body json.RawMessage) string {
	var node APISIXSingleResponse
	if json.Unmarshal(body, &node) != nil {
		return ""
	}
	return node.Key[strings.LastIndex(node.Key, "/")+1:]
}

func NewAPISIXClient(cfg *config.APISIXConfig, logger *zap.Logger) *APISIXClient {
	return &APISIXClient{
		baseURL:    cfg.AdminURL,
		apiKey:     cfg.APIKey,
		controlURL: cfg.ControlURL,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		logger: logger,
	}
}

type APISIXNode struct {
	Key           string          `json:"key"`
	Value         json.RawMessage `json:"value"`
	ModifiedIndex int64           `json:"modifiedIndex,omitempty"`
	CreatedIndex  int64           `json:"createdIndex,omitempty"`
}

type APISIXListResponse struct {
	List  []APISIXNode `json:"list"`
	Total int          `json:"total"`
}

type APISIXSingleResponse struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type APISIXErrorResponse struct {
	ErrorMsg string `json:"error_msg"`
}

func (c *APISIXClient) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	if admin := c.admin(ctx); admin != nil {
		req, err := http.NewRequestWithContext(ctx, method, storeBase+"/apisix/admin"+path, body)
		if err != nil {
			return nil, fmt.Errorf("creating request: %w", err)
		}
		return admin.RoundTrip(req)
	}
	url := c.baseURL + "/apisix/admin" + path
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("X-API-KEY", c.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}

	return resp, nil
}

// GatewayError is the gateway's answer to a request it refused. Its message
// may repeat what it was sent, so it goes back to the caller but never into
// the audit log.
type GatewayError struct {
	Status  int
	Message string
}

func (e *GatewayError) Error() string {
	return fmt.Sprintf("gateway error (%d): %s", e.Status, e.Message)
}

func (c *APISIXClient) readResponse(resp *http.Response) (json.RawMessage, error) {
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}

	if resp.StatusCode >= 400 {
		var apiErr APISIXErrorResponse
		if json.Unmarshal(bodyBytes, &apiErr) == nil && apiErr.ErrorMsg != "" {
			return nil, &GatewayError{Status: resp.StatusCode, Message: apiErr.ErrorMsg}
		}
		return nil, &GatewayError{Status: resp.StatusCode, Message: string(bodyBytes)}
	}

	return bodyBytes, nil
}

// HealthCheck tests connection to APISIX Admin API
func (c *APISIXClient) HealthCheck(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodGet, "/routes", nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("APISIX returned status %d", resp.StatusCode)
	}
	return nil
}

// Generic CRUD operations

func (c *APISIXClient) List(ctx context.Context, resource string) (*APISIXListResponse, error) {
	resp, err := c.do(ctx, http.MethodGet, "/"+resource, nil)
	if err != nil {
		return nil, err
	}

	body, err := c.readResponse(resp)
	if err != nil {
		return nil, err
	}

	var result APISIXListResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parsing list response: %w", err)
	}

	return &result, nil
}

func (c *APISIXClient) Get(ctx context.Context, resource, id string) (json.RawMessage, error) {
	resp, err := c.do(ctx, http.MethodGet, "/"+resource+"/"+id, nil)
	if err != nil {
		return nil, err
	}

	body, err := c.readResponse(resp)
	if err != nil {
		return nil, err
	}

	return body, nil
}

func (c *APISIXClient) Create(ctx context.Context, resource string, data json.RawMessage) (json.RawMessage, error) {
	resp, err := c.do(ctx, http.MethodPost, "/"+resource, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	body, err := c.readResponse(resp)
	if err == nil {
		c.recordPut(ctx, resource, idFromKey(body), data)
	}
	return body, err
}

func (c *APISIXClient) CreateWithID(ctx context.Context, resource, id string, data json.RawMessage) (json.RawMessage, error) {
	resp, err := c.do(ctx, http.MethodPut, "/"+resource+"/"+id, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	body, err := c.readResponse(resp)
	if err == nil {
		c.recordPut(ctx, resource, id, data)
	}
	return body, err
}

func (c *APISIXClient) Update(ctx context.Context, resource, id string, data json.RawMessage) (json.RawMessage, error) {
	resp, err := c.do(ctx, http.MethodPut, "/"+resource+"/"+id, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	body, err := c.readResponse(resp)
	if err == nil {
		c.recordPut(ctx, resource, id, data)
	}
	return body, err
}

func (c *APISIXClient) Patch(ctx context.Context, resource, id string, data json.RawMessage) (json.RawMessage, error) {
	resp, err := c.do(ctx, http.MethodPatch, "/"+resource+"/"+id, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	body, err := c.readResponse(resp)
	if err == nil {
		c.recordPut(ctx, resource, id, data)
	}
	return body, err
}

func (c *APISIXClient) Delete(ctx context.Context, resource, id string) error {
	resp, err := c.do(ctx, http.MethodDelete, "/"+resource+"/"+id, nil)
	if err != nil {
		return err
	}

	if resp.StatusCode >= 400 {
		_, err := c.readResponse(resp)
		return fmt.Errorf("delete failed: %w", err)
	}

	resp.Body.Close()
	c.recordDelete(ctx, resource, id)
	return nil
}

// Plugin-specific methods

func (c *APISIXClient) ListPlugins(ctx context.Context) (json.RawMessage, error) {
	resp, err := c.do(ctx, http.MethodGet, "/plugins/list", nil)
	if err != nil {
		return nil, err
	}
	return c.readResponse(resp)
}

func (c *APISIXClient) GetPluginSchema(ctx context.Context, name string) (json.RawMessage, error) {
	resp, err := c.do(ctx, http.MethodGet, "/schema/plugins/"+name, nil)
	if err != nil {
		return nil, err
	}
	return c.readResponse(resp)
}

func (c *APISIXClient) ValidateSchema(ctx context.Context, resource string, data json.RawMessage) error {
	resp, err := c.do(ctx, http.MethodPost, "/schema/validate/"+resource, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		body, _ := c.readResponse(resp)
		return fmt.Errorf("validation failed: %s", string(body))
	}
	resp.Body.Close()
	return nil
}

// ReloadPlugins triggers a hot-reload of all APISIX plugins (zero downtime)
func (c *APISIXClient) ReloadPlugins(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodPut, "/plugins/reload", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("plugin reload failed (%d): %s", resp.StatusCode, string(body))
	}

	return nil
}

// Control API methods (port 9090, no auth required)

func (c *APISIXClient) GetUpstreamHealth(ctx context.Context) (json.RawMessage, error) {
	if a := c.admin(ctx); a != nil {
		return a.upstreamHealth(ctx)
	}
	url := c.controlURL + "/v1/healthcheck"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating control request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling control API: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading control response: %w", err)
	}

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("control API error (%d): %s", resp.StatusCode, string(body))
	}

	return body, nil
}
