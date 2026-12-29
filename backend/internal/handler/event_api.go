// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

// EventApiHandler handles Event API CRUD and deploy/undeploy operations.
type EventApiHandler struct {
	repo        *repository.EventApiRepository
	deployer    *service.EventApiDeployer
	auditLogger *middleware.AuditLogger
}

// NewEventApiHandler creates a new EventApiHandler.
func NewEventApiHandler(repo *repository.EventApiRepository, deployer *service.EventApiDeployer, auditLogger *middleware.AuditLogger) *EventApiHandler {
	return &EventApiHandler{repo: repo, deployer: deployer, auditLogger: auditLogger}
}

// List returns all Event APIs.
func (h *EventApiHandler) List(c *gin.Context) {
	items, err := h.repo.List(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if items == nil {
		items = []model.EventApi{}
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

// Get returns a single Event API by ID.
func (h *EventApiHandler) Get(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid ID"}})
		return
	}

	ea, err := h.repo.GetByID(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if ea == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "event api not found"}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": ea})
}

// Accept the old input spelling for one release. Only the canonical
// plugins field is stored or sent back to clients.
type eventPluginFields struct {
	Plugins       json.RawMessage `json:"plugins"`
	LegacyPlugins json.RawMessage `json:"apisix_plugins"`
}

func (p *eventPluginFields) normalizePlugins(c *gin.Context) bool {
	if p.LegacyPlugins != nil {
		if p.Plugins != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "plugins and apisix_plugins cannot be supplied together"}})
			return false
		}
		p.Plugins = p.LegacyPlugins
	}
	if p.Plugins != nil {
		if err := checkEventPlugins(p.Plugins); err != nil {
			c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_PLUGINS", err.Error()))
			return false
		}
	}
	return true
}

// reservedEventPlugins are set by the Event API's routes themselves.
var reservedEventPlugins = map[string]string{
	"proxy-rewrite": "its routes set their own, which maps the path to the Event Gateway and adds its key",
}

// checkEventPlugins accepts an object of plugin configurations, each an
// object, without the plugins the routes reserve.
func checkEventPlugins(raw json.RawMessage) error {
	var plugins map[string]json.RawMessage
	if err := json.Unmarshal(raw, &plugins); err != nil || plugins == nil {
		return errors.New("plugins must be an object of plugin configurations")
	}
	for _, name := range slices.Sorted(maps.Keys(plugins)) {
		if name == "" {
			return errors.New("plugins: a plugin needs a name")
		}
		if why, ok := reservedEventPlugins[name]; ok {
			return fmt.Errorf("plugins: %s cannot be set on an Event API: %s", name, why)
		}
		var config map[string]json.RawMessage
		if err := json.Unmarshal(plugins[name], &config); err != nil || config == nil {
			return fmt.Errorf("plugins: the configuration of %s must be an object", name)
		}
	}
	return nil
}

type createEventApiRequest struct {
	Name              string    `json:"name" binding:"required"`
	Description       string    `json:"description"`
	Slug              string    `json:"slug" binding:"required"`
	KafkaConnectionID uuid.UUID `json:"kafka_connection_id" binding:"required"`
	TopicName         string    `json:"topic_name" binding:"required"`
	RestProduce       *bool     `json:"rest_produce"`
	RestConsume       *bool     `json:"rest_consume"`
	SSEEnabled        *bool     `json:"sse_enabled"`
	WebsocketEnabled  *bool     `json:"websocket_enabled"`
	WebsocketPublish  *bool     `json:"websocket_publish"`
	// WebsocketAllowedOrigins: see normalizeWebSocketOrigins.
	WebsocketAllowedOrigins []string `json:"websocket_allowed_origins"`
	WebhookEnabled          *bool    `json:"webhook_enabled"`
	ContextPath             string   `json:"context_path"`
	eventPluginFields
	ConsumerGroupPrefix string `json:"consumer_group_prefix"`
	AutoOffsetReset     string `json:"auto_offset_reset"`
	SchemaValidation    *bool  `json:"schema_validation"`
}

// Create creates a new Event API in draft status.
func (h *EventApiHandler) Create(c *gin.Context) {
	var req createEventApiRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	if !req.normalizePlugins(c) {
		return
	}

	if strings.TrimSpace(req.Slug) == "" {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_SLUG", service.ErrEventApiBlankSlug.Error()))
		return
	}
	contextPath := req.ContextPath
	if contextPath == "" {
		contextPath = "/events"
	}
	consumerGroupPrefix := req.ConsumerGroupPrefix
	if consumerGroupPrefix == "" {
		consumerGroupPrefix = "fuseone-eg"
	}
	autoOffsetReset := req.AutoOffsetReset
	if autoOffsetReset == "" {
		autoOffsetReset = "latest"
	}
	if !model.ValidAutoOffsetResets[autoOffsetReset] {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "auto_offset_reset must be 'latest' or 'earliest'"}})
		return
	}

	origins, err := normalizeWebSocketOrigins(req.WebsocketAllowedOrigins)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	plugins := req.Plugins
	if plugins == nil {
		plugins = json.RawMessage(`{}`)
	}

	var createdBy *uuid.UUID
	if uid, ok := middleware.GetUserID(c); ok {
		createdBy = &uid
	}

	ea := &model.EventApi{
		Name:                    req.Name,
		Description:             req.Description,
		Slug:                    req.Slug,
		KafkaConnectionID:       req.KafkaConnectionID,
		TopicName:               req.TopicName,
		RestProduce:             boolDefault(req.RestProduce, true),
		RestConsume:             boolDefault(req.RestConsume, false),
		SSEEnabled:              boolDefault(req.SSEEnabled, true),
		WebsocketEnabled:        boolDefault(req.WebsocketEnabled, false),
		WebsocketPublish:        boolDefault(req.WebsocketPublish, false),
		WebsocketAllowedOrigins: origins,
		WebhookEnabled:          boolDefault(req.WebhookEnabled, false),
		ContextPath:             contextPath,
		Plugins:                 plugins,
		ConsumerGroupPrefix:     consumerGroupPrefix,
		AutoOffsetReset:         autoOffsetReset,
		SchemaValidation:        boolDefault(req.SchemaValidation, false),
		Status:                  "draft",
		CreatedBy:               createdBy,
	}

	if !h.validTopic(c, ea) {
		return
	}

	if err := h.repo.Create(c.Request.Context(), ea); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	idStr := ea.ID.String()
	h.auditLogger.LogSuccess(c, "create", "event_api", &idStr, "")
	c.JSON(http.StatusCreated, gin.H{"data": ea})
}

type updateEventApiRequest struct {
	Name              *string    `json:"name"`
	Description       *string    `json:"description"`
	Slug              *string    `json:"slug"`
	KafkaConnectionID *uuid.UUID `json:"kafka_connection_id"`
	TopicName         *string    `json:"topic_name"`
	RestProduce       *bool      `json:"rest_produce"`
	RestConsume       *bool      `json:"rest_consume"`
	SSEEnabled        *bool      `json:"sse_enabled"`
	WebsocketEnabled  *bool      `json:"websocket_enabled"`
	WebsocketPublish  *bool      `json:"websocket_publish"`
	// WebsocketAllowedOrigins replaces the list when present.
	WebsocketAllowedOrigins *[]string `json:"websocket_allowed_origins"`
	WebhookEnabled          *bool     `json:"webhook_enabled"`
	ContextPath             *string   `json:"context_path"`
	eventPluginFields
	ConsumerGroupPrefix *string `json:"consumer_group_prefix"`
	AutoOffsetReset     *string `json:"auto_offset_reset"`
	SchemaValidation    *bool   `json:"schema_validation"`
}

// Update updates an existing Event API.
func (h *EventApiHandler) Update(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid ID"}})
		return
	}

	existing, err := h.repo.GetByID(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if existing == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "event api not found"}})
		return
	}

	var req updateEventApiRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	if !req.normalizePlugins(c) {
		return
	}

	if req.Name != nil {
		existing.Name = *req.Name
	}
	if req.Description != nil {
		existing.Description = *req.Description
	}
	if req.Slug != nil {
		if strings.TrimSpace(*req.Slug) == "" {
			c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_SLUG", service.ErrEventApiBlankSlug.Error()))
			return
		}
		existing.Slug = *req.Slug
	}
	previousConnection, previousTopic, previousProduce := existing.KafkaConnectionID, existing.TopicName, existing.RestProduce
	if req.KafkaConnectionID != nil {
		existing.KafkaConnectionID = *req.KafkaConnectionID
	}
	if req.TopicName != nil {
		existing.TopicName = *req.TopicName
	}
	if req.RestProduce != nil {
		existing.RestProduce = *req.RestProduce
	}
	if req.RestConsume != nil {
		existing.RestConsume = *req.RestConsume
	}
	if req.SSEEnabled != nil {
		existing.SSEEnabled = *req.SSEEnabled
	}
	if req.WebsocketEnabled != nil {
		existing.WebsocketEnabled = *req.WebsocketEnabled
	}
	if req.WebsocketPublish != nil {
		existing.WebsocketPublish = *req.WebsocketPublish
	}
	if req.WebsocketAllowedOrigins != nil {
		origins, err := normalizeWebSocketOrigins(*req.WebsocketAllowedOrigins)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
			return
		}
		existing.WebsocketAllowedOrigins = origins
	}
	if req.WebhookEnabled != nil {
		existing.WebhookEnabled = *req.WebhookEnabled
	}
	if req.ContextPath != nil {
		existing.ContextPath = *req.ContextPath
	}
	if req.Plugins != nil {
		existing.Plugins = req.Plugins
	}
	if req.ConsumerGroupPrefix != nil {
		existing.ConsumerGroupPrefix = *req.ConsumerGroupPrefix
	}
	if req.AutoOffsetReset != nil {
		if !model.ValidAutoOffsetResets[*req.AutoOffsetReset] {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "auto_offset_reset must be 'latest' or 'earliest'"}})
			return
		}
		existing.AutoOffsetReset = *req.AutoOffsetReset
	}
	if req.SchemaValidation != nil {
		existing.SchemaValidation = *req.SchemaValidation
	}
	// Checked when the topic, its connection or produce change, so other
	// edits of an older Event API still save.
	topicChanged := previousConnection != existing.KafkaConnectionID || previousTopic != existing.TopicName || previousProduce != existing.RestProduce
	if topicChanged && !h.validTopic(c, existing) {
		return
	}

	if err := h.repo.Update(c.Request.Context(), existing); errors.Is(err, repository.ErrEventApiSlugDeployed) {
		c.JSON(http.StatusConflict, model.NewErrorResponse("SLUG_DEPLOYED", err.Error()))
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	existing.MarkOutdated()
	idStr := id.String()
	h.auditLogger.LogSuccess(c, "update", "event_api", &idStr, "")
	c.JSON(http.StatusOK, gin.H{"data": existing})
}

// deploymentError answers an error of a deployment, an undeployment or a
// deletion, and reports whether there was one.
func deploymentError(c *gin.Context, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, service.ErrEventApiNotFound):
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", err.Error()))
	case errors.Is(err, service.ErrEnvironmentNotFound):
		c.JSON(http.StatusNotFound, model.NewErrorResponse("ENVIRONMENT_NOT_FOUND", err.Error()))
	case errors.Is(err, service.ErrEventApiBlankSlug):
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_SLUG", err.Error()))
	case errors.Is(err, service.ErrUnsupportedPlugin):
		c.JSON(http.StatusUnprocessableEntity, model.NewErrorResponse("UNSUPPORTED_PLUGIN", err.Error()))
	case errors.Is(err, service.ErrEventApiSnapshotSlug):
		c.JSON(http.StatusConflict, model.NewErrorResponse("SLUG_CHANGED", err.Error()))
	case errors.Is(err, service.ErrEventApiDeployedMeanwhile):
		c.JSON(http.StatusConflict, model.NewErrorResponse("DEPLOYED_MEANWHILE", err.Error()))
	default:
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DEPLOYMENT_ERROR", err.Error()))
	}
	return true
}

// Delete removes the Event API's routes in every environment, then the
// Event API.
func (h *EventApiHandler) Delete(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid ID"}})
		return
	}
	idStr := id.String()
	if err := h.deployer.Delete(c.Request.Context(), id); deploymentError(c, err) {
		h.auditLogger.LogError(c, "delete", "event_api", &idStr, "", err.Error())
		return
	}
	h.auditLogger.LogSuccess(c, "delete", "event_api", &idStr, "")
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"message": "deleted"}})
}

// Deploy publishes the Event API's routes in the request's environment
// (X-Environment-ID; the default one without it), and answers the Event
// API with its deployments.
func (h *EventApiHandler) Deploy(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid ID"}})
		return
	}
	var deployedBy *uuid.UUID
	if uid, ok := middleware.GetUserID(c); ok {
		deployedBy = &uid
	}
	idStr := id.String()
	env, ok := resolveEnvID(c)
	if !ok {
		return
	}
	d, err := h.deployer.Deploy(c.Request.Context(), id, env, deployedBy)
	if deploymentError(c, err) {
		h.auditLogger.LogError(c, "deploy", "event_api", &idStr, "", err.Error())
		return
	}
	h.auditLogger.LogSuccess(c, "deploy", "event_api", &idStr, environmentDetails(d.EnvironmentID))
	h.answerEventApi(c, id)
}

// Undeploy removes the Event API's routes from the request's environment.
func (h *EventApiHandler) Undeploy(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid ID"}})
		return
	}
	idStr := id.String()
	env, ok := resolveEnvID(c)
	if !ok {
		return
	}
	if err := h.deployer.Undeploy(c.Request.Context(), id, env); deploymentError(c, err) {
		h.auditLogger.LogError(c, "undeploy", "event_api", &idStr, "", err.Error())
		return
	}
	h.auditLogger.LogSuccess(c, "undeploy", "event_api", &idStr, environmentDetails(env))
	h.answerEventApi(c, id)
}

func environmentDetails(env uuid.UUID) string {
	if env == uuid.Nil {
		return `{"environment_id":"default"}`
	}
	return `{"environment_id":"` + env.String() + `"}`
}

// answerEventApi answers the Event API as it is now.
func (h *EventApiHandler) answerEventApi(c *gin.Context, id uuid.UUID) {
	ea, err := h.repo.GetByID(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if ea == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", service.ErrEventApiNotFound.Error()))
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": ea})
}

func boolDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

// Only an omitted header selects the default environment. A malformed
// selection must never replace or remove the default environment's routes.
func resolveEnvID(c *gin.Context) (uuid.UUID, bool) {
	values := c.Request.Header.Values("X-Environment-ID")
	switch len(values) {
	case 0:
		return uuid.Nil, true
	case 1:
		if id, err := uuid.Parse(values[0]); err == nil && id != uuid.Nil {
			return id, true
		}
	}
	c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_ENVIRONMENT_ID", "X-Environment-ID must be a single non-zero UUID"))
	return uuid.Nil, false
}

// validTopic checks the topic against its connection: on NATS a subject,
// without wildcards when the Event API produces. Otherwise it answers.
func (h *EventApiHandler) validTopic(c *gin.Context, ea *model.EventApi) bool {
	kind, err := h.repo.ConnectionType(c.Request.Context(), ea.KafkaConnectionID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return false
	}
	if kind != "nats" {
		return true
	}
	if err := validNATSSubject(ea.TopicName); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return false
	}
	if ea.RestProduce && strings.ContainsAny(ea.TopicName, "*>") {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "a subject with wildcards (* or >) can be read but not produced to: turn REST produce off, or name a subject"}})
		return false
	}
	return true
}

// validNATSSubject: tokens separated by dots, none empty or with
// whitespace; * stands for a whole token, > for the last one.
func validNATSSubject(subject string) error {
	tokens := strings.Split(subject, ".")
	for i, t := range tokens {
		switch {
		case t == "" || strings.ContainsAny(t, " \t\r\n"):
			return fmt.Errorf("invalid NATS subject %q: tokens separated by dots, without spaces", subject)
		case t == ">" && i != len(tokens)-1:
			return fmt.Errorf("invalid NATS subject %q: > must be the last token", subject)
		case t != "*" && t != ">" && strings.ContainsAny(t, "*>"):
			return fmt.Errorf("invalid NATS subject %q: * and > stand for whole tokens", subject)
		}
	}
	return nil
}
