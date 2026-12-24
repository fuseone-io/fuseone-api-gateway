// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// LogEngineStore keeps each environment's log engine (LogEngineRepository).
type LogEngineStore interface {
	Get(ctx context.Context, env uuid.UUID) (*repository.LogEngine, error)
	Put(ctx context.Context, e *repository.LogEngine) error
}

// Sealer encrypts the secrets kept in the database (service.CryptoService).
type Sealer interface {
	Encrypt(plaintext []byte) ([]byte, error)
	Decrypt(data []byte) ([]byte, error)
}

const (
	EngineNone     = "none"
	EngineLogStore = "logstore"
)

// The query parameters passed on to `fuseone-gw logs serve`. The
// environment is not: it is the console's.
var logsParams = []string{
	"from", "to", "route_id", "service_id", "consumer", "client_ip", "trace_id",
	"method", "host", "kind", "status", "min_latency_ms", "q", "limit", "cursor",
	"waf", "waf_profile", "waf_rule", "callout",
}

var storeEnvironment = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// LogsHandler reads an environment's access logs from its log engine:
// fuseone-gw's log store, through `fuseone-gw logs serve`, which reads the
// bucket the data planes write to.
type LogsHandler struct {
	store  LogEngineStore
	sealer Sealer
	envOf  func(context.Context, uuid.UUID) (uuid.UUID, error)
	slugOf func(context.Context, uuid.UUID) (string, error)
	audit  Auditor
	client *http.Client
}

func NewLogsHandler(store LogEngineStore, sealer Sealer,
	envOf func(context.Context, uuid.UUID) (uuid.UUID, error),
	slugOf func(context.Context, uuid.UUID) (string, error), audit Auditor) *LogsHandler {
	return &LogsHandler{
		store: store, sealer: sealer, envOf: envOf, slugOf: slugOf, audit: audit,
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

// logEngineView is what the console sees of an engine: never its token.
type logEngineView struct {
	Engine           string     `json:"engine"`
	URL              string     `json:"url"`
	StoreEnvironment string     `json:"store_environment"`
	HasToken         bool       `json:"has_token"`
	UpdatedAt        *time.Time `json:"updated_at,omitempty"`
}

func view(e *repository.LogEngine) logEngineView {
	if e == nil {
		return logEngineView{Engine: EngineNone}
	}
	v := logEngineView{Engine: e.Engine, URL: e.URL, StoreEnvironment: e.StoreEnvironment,
		HasToken: len(e.Token) > 0}
	if !e.UpdatedAt.IsZero() {
		t := e.UpdatedAt
		v.UpdatedAt = &t
	}
	return v
}

func pathEnv(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_ID", "invalid environment ID"))
		return uuid.Nil, false
	}
	return id, true
}

// GetEngine answers environment :id's log engine.
func (h *LogsHandler) GetEngine(c *gin.Context) {
	env, ok := pathEnv(c)
	if !ok {
		return
	}
	e, err := h.store.Get(c.Request.Context(), env)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(view(e)))
}

type logEngineInput struct {
	Engine           string  `json:"engine"`
	URL              string  `json:"url"`
	Token            *string `json:"token"`
	ClearToken       bool    `json:"clear_token"`
	StoreEnvironment string  `json:"store_environment"`
}

func validURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("url must be http(s)://host[:port] of fuseone-gw logs serve")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// PutEngine sets environment :id's log engine. A token left out keeps the
// saved one; clear_token drops it.
func (h *LogsHandler) PutEngine(c *gin.Context) {
	env, ok := pathEnv(c)
	if !ok {
		return
	}
	var in logEngineInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_BODY", err.Error()))
		return
	}
	ctx := c.Request.Context()
	current, err := h.store.Get(ctx, env)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	e := repository.LogEngine{EnvironmentID: env, Engine: in.Engine}
	switch in.Engine {
	case EngineNone:
	case EngineLogStore:
		if e.URL, err = validURL(in.URL); err != nil {
			c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_URL", err.Error()))
			return
		}
		e.StoreEnvironment = strings.TrimSpace(in.StoreEnvironment)
		if e.StoreEnvironment != "" && !storeEnvironment.MatchString(e.StoreEnvironment) {
			c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_ENVIRONMENT",
				"store_environment: letters, digits, - and _ only"))
			return
		}
	default:
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_ENGINE",
			"engine must be none or logstore"))
		return
	}
	switch {
	case in.ClearToken || in.Engine == EngineNone:
	case in.Token != nil && *in.Token != "":
		if e.Token, err = h.sealer.Encrypt([]byte(*in.Token)); err != nil {
			c.JSON(http.StatusInternalServerError, model.NewErrorResponse("CRYPTO_ERROR", err.Error()))
			return
		}
	case current != nil:
		e.Token = current.Token
	}
	id := env.String()
	details, _ := json.Marshal(gin.H{"engine": e.Engine, "url": e.URL,
		"store_environment": e.StoreEnvironment, "has_token": len(e.Token) > 0})
	if err := h.store.Put(ctx, &e); err != nil {
		h.audit.LogError(c, "log_engine.update", "environment", &id, string(details), err.Error())
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	h.audit.LogSuccess(c, "log_engine.update", "environment", &id, string(details))
	c.JSON(http.StatusOK, model.NewDataResponse(view(&e)))
}

// call asks `logs serve` at base for path, with the token if any; the body
// and status, or an error when it could not be reached.
func (h *LogsHandler) call(ctx context.Context, base, token, path string, q url.Values) (int, []byte, error) {
	target := base + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	return resp.StatusCode, body, err
}

// engineError is the message of a reply from `logs serve` that is not 200.
func engineError(status int, body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return e.Error
	}
	return fmt.Sprintf("log engine answered %d", status)
}

func (h *LogsHandler) token(e *repository.LogEngine) (string, error) {
	if e == nil || len(e.Token) == 0 {
		return "", nil
	}
	t, err := h.sealer.Decrypt(e.Token)
	return string(t), err
}

type logEngineTest struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

// TestEngine checks that `logs serve` answers at the URL given, with the
// token given (or the saved one), and lists the environments it holds.
func (h *LogsHandler) TestEngine(c *gin.Context) {
	env, ok := pathEnv(c)
	if !ok {
		return
	}
	var in logEngineTest
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_BODY", err.Error()))
		return
	}
	base, err := validURL(in.URL)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_URL", err.Error()))
		return
	}
	token := in.Token
	if token == "" {
		saved, err := h.store.Get(c.Request.Context(), env)
		if err == nil {
			token, err = h.token(saved)
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
			return
		}
	}
	start := time.Now()
	status, body, err := h.call(c.Request.Context(), base, token, "/v1/environments", nil)
	result := gin.H{"latency_ms": time.Since(start).Milliseconds()}
	switch {
	case err != nil:
		result["success"], result["message"] = false, "unreachable: "+err.Error()
	case status != http.StatusOK:
		result["success"], result["message"] = false, engineError(status, body)
	default:
		var envs struct {
			Environments []string `json:"environments"`
		}
		_ = json.Unmarshal(body, &envs)
		if envs.Environments == nil {
			envs.Environments = []string{}
		}
		result["success"], result["message"], result["environments"] = true, "Connected", envs.Environments
	}
	c.JSON(http.StatusOK, model.NewDataResponse(result))
}

// current is the request's environment and its engine (nil when none).
func (h *LogsHandler) current(c *gin.Context) (uuid.UUID, *repository.LogEngine, bool) {
	env, err := h.envOf(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("ENVIRONMENT_ERROR", err.Error()))
		return uuid.Nil, nil, false
	}
	e, err := h.store.Get(c.Request.Context(), env)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return uuid.Nil, nil, false
	}
	if e != nil && e.Engine == EngineNone {
		e = nil
	}
	return env, e, true
}

// CurrentEngine answers whether the request's environment has a log engine.
func (h *LogsHandler) CurrentEngine(c *gin.Context) {
	env, e, ok := h.current(c)
	if !ok {
		return
	}
	v := view(e)
	c.JSON(http.StatusOK, model.NewDataResponse(gin.H{
		"environment_id": env, "engine": v.Engine, "configured": e != nil,
	}))
}

// Search answers a page of the request's environment's access logs.
func (h *LogsHandler) Search(c *gin.Context) {
	env, e, ok := h.current(c)
	if !ok {
		return
	}
	if e == nil {
		c.JSON(http.StatusConflict, model.NewErrorResponse("LOG_ENGINE_NOT_CONFIGURED",
			"this environment has no log engine; set one in Settings > Environments"))
		return
	}
	ctx := c.Request.Context()
	storeEnv := e.StoreEnvironment
	if storeEnv == "" {
		slug, err := h.slugOf(ctx, env)
		if err != nil {
			c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
			return
		}
		storeEnv = slug
	}
	q := url.Values{"environment": {storeEnv}}
	for _, p := range logsParams {
		if v := c.Query(p); v != "" {
			q.Set(p, v)
		}
	}
	token, err := h.token(e)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("CRYPTO_ERROR", err.Error()))
		return
	}
	status, body, err := h.call(ctx, e.URL, token, "/v1/logs", q)
	switch {
	case err != nil:
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("LOG_ENGINE_UNREACHABLE", err.Error()))
	case status == http.StatusBadRequest:
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_QUERY", engineError(status, body)))
	case status != http.StatusOK:
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("LOG_ENGINE_ERROR", engineError(status, body)))
	default:
		c.JSON(http.StatusOK, model.NewDataResponse(json.RawMessage(body)))
	}
}
