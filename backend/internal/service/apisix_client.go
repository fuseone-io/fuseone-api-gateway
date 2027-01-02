// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go.uber.org/zap"
	"io"
	"net/http"

	"github.com/fuseone/api-gateway/internal/sealing"
)

// APISIXClient speaks the Admin API's shape (the console, its handlers and
// services were written against it) to the gateway store in Postgres. No
// request leaves the process: there is no Admin API to dial.
type APISIXClient struct {
	logger *zap.Logger

	// transport answers in place of the store (NewAPISIXClientWith); tests
	// use it to stand an Admin API in.
	transport http.RoundTripper

	sealer *sealing.Sealer

	// store answers an environment's requests (NewStoreAdminClient);
	// storeFor picks it per request (the fallback client follows the
	// default environment).
	store    *storeAdmin
	storeFor func(context.Context) *storeAdmin
}

// admin is the store answering this request, nil when there is none.
func (c *APISIXClient) admin(ctx context.Context) *storeAdmin {
	if c.store != nil {
		return c.store
	}
	if c.storeFor != nil {
		return c.storeFor(ctx)
	}
	return nil
}

// SetSealer makes certificates recorded with their private keys, sealed:
// APISIX never returns them, so they are taken from the request. Without a
// sealer certificates are recorded without keys (data planes skip them).
func (c *APISIXClient) SetSealer(s *sealing.Sealer) { c.sealer = s }

// NewAPISIXClientWith makes a client whose requests rt answers in process:
// Admin API paths under /apisix/admin, the upstream health under
// /v1/healthcheck. It exists for tests; the gateway-api's clients come from
// the registry, on the store.
func NewAPISIXClientWith(rt http.RoundTripper, logger *zap.Logger) *APISIXClient {
	return &APISIXClient{transport: rt, logger: logger}
}

// errNoStore is the answer of a client with nothing to answer from: no
// store (no default environment, or none set) and no transport.
var errNoStore = fmt.Errorf("gateway store unavailable for this environment")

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
	// Of the gateway store's conflicts only.
	ErrorCode string          `json:"error_code,omitempty"`
	Details   json.RawMessage `json:"details,omitempty"`
}

func (c *APISIXClient) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	if admin := c.admin(ctx); admin != nil {
		req, err := http.NewRequestWithContext(ctx, method, storeBase+"/apisix/admin"+path, body)
		if err != nil {
			return nil, fmt.Errorf("creating request: %w", err)
		}
		return admin.RoundTrip(req)
	}
	if c.transport == nil {
		return nil, errNoStore
	}
	req, err := http.NewRequestWithContext(ctx, method, storeBase+"/apisix/admin"+path, body)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.transport.RoundTrip(req)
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
	// Code names a refusal of the gateway store the caller can act on,
	// such as OVERLAPPING_ROUTE; "" for any other.
	Code string
	// Details of a refusal by Code, when it has any.
	Details any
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
			e := &GatewayError{Status: resp.StatusCode, Message: apiErr.ErrorMsg, Code: apiErr.ErrorCode}
			if len(apiErr.Details) > 0 {
				e.Details = apiErr.Details
			}
			return nil, e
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

	return c.readResponse(resp)
}

func (c *APISIXClient) CreateWithID(ctx context.Context, resource, id string, data json.RawMessage) (json.RawMessage, error) {
	return c.Update(ctx, resource, id, data)
}

func (c *APISIXClient) Update(ctx context.Context, resource, id string, data json.RawMessage) (json.RawMessage, error) {
	result, _, err := c.WriteResource(ctx, http.MethodPut, resource, id, data)
	return result, err
}

func (c *APISIXClient) Patch(ctx context.Context, resource, id string, data json.RawMessage) (json.RawMessage, error) {
	result, _, err := c.WriteResource(ctx, http.MethodPatch, resource, id, data)
	return result, err
}

// WriteResource reports whether the store changed under the revision lock.
func (c *APISIXClient) WriteResource(ctx context.Context, method, resource, id string, data json.RawMessage) (json.RawMessage, bool, error) {
	if method != http.MethodPut && method != http.MethodPatch {
		return nil, false, fmt.Errorf("unsupported write method %s", method)
	}
	resp, err := c.do(ctx, method, "/"+resource+"/"+id, bytes.NewReader(data))
	if err != nil {
		return nil, false, err
	}
	result, err := c.readResponse(resp)
	return result, err == nil && resp.Header.Get(unchangedHeader) != "1", err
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

// GetUpstreamHealth is the environment's upstream health in the shape of
// APISIX's Control API (/v1/healthcheck), from its data planes' reports.
func (c *APISIXClient) GetUpstreamHealth(ctx context.Context) (json.RawMessage, error) {
	if a := c.admin(ctx); a != nil {
		return a.upstreamHealth(ctx)
	}
	if c.transport == nil {
		return nil, errNoStore
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, storeBase+"/v1/healthcheck", nil)
	if err != nil {
		return nil, fmt.Errorf("creating control request: %w", err)
	}

	resp, err := c.transport.RoundTrip(req)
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
