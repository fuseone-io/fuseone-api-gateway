// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/service"
)

// ConsumerGroupsHandler proxies consumer group operations to the Event Gateway.
type ConsumerGroupsHandler struct {
	egURL      string
	token      string
	httpClient *http.Client
	logger     *zap.Logger
}

// token is the Event Gateway's internal token (FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN).
func NewConsumerGroupsHandler(eventGatewayURL, token string, logger *zap.Logger) *ConsumerGroupsHandler {
	return &ConsumerGroupsHandler{
		egURL:      eventGatewayURL,
		token:      token,
		httpClient: &http.Client{Timeout: 15 * time.Second},
		logger:     logger,
	}
}

// List proxies GET /internal/event-apis/:id/consumer-groups from Event Gateway.
func (h *ConsumerGroupsHandler) List(c *gin.Context) {
	h.proxy(c, http.MethodGet, nil, "consumer-groups")
}

// Describe proxies GET /internal/event-apis/:id/consumer-groups/:groupId from Event Gateway.
func (h *ConsumerGroupsHandler) Describe(c *gin.Context) {
	h.proxy(c, http.MethodGet, nil, "consumer-groups", c.Param("groupId"))
}

// ResetOffsets proxies POST /internal/event-apis/:id/consumer-groups/:groupId/reset from Event Gateway.
func (h *ConsumerGroupsHandler) ResetOffsets(c *gin.Context) {
	h.proxy(c, http.MethodPost, c.Request.Body, "consumer-groups", c.Param("groupId"), "reset")
}

// proxy calls /internal/event-apis/<id>/<segments...> on the Event Gateway.
func (h *ConsumerGroupsHandler) proxy(c *gin.Context, method string, body io.Reader, segments ...string) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid event api id"})
		return
	}
	req, err := service.NewEventGatewayRequest(c.Request.Context(), method, h.egURL, h.token, body,
		append([]string{"event-apis", id.String()}, segments...)...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create request"})
		return
	}
	url := req.URL.String()
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := h.httpClient.Do(req)
	if err != nil {
		h.logger.Error("proxy to event gateway", zap.Error(err), zap.String("url", url))
		c.JSON(http.StatusBadGateway, gin.H{"error": "event gateway unavailable"})
		return
	}
	defer resp.Body.Close()
	// The Event Gateway refusing the backend is not the user's session
	// ending: never pass its 401 on.
	if resp.StatusCode == http.StatusUnauthorized {
		h.logger.Error(service.ErrEventGatewayToken)
		c.JSON(http.StatusBadGateway, gin.H{"error": service.ErrEventGatewayToken})
		return
	}

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1MB limit
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read response"})
		return
	}

	// Forward as JSON
	var result interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		c.Data(resp.StatusCode, "application/json", respBody)
		return
	}
	c.JSON(resp.StatusCode, result)
}
