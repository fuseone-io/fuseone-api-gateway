// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/service"
)

type HealthHandler struct {
	pool     *pgxpool.Pool
	registry *service.APISIXClientRegistry
}

func NewHealthHandler(pool *pgxpool.Pool, registry *service.APISIXClientRegistry) *HealthHandler {
	return &HealthHandler{pool: pool, registry: registry}
}

func (h *HealthHandler) Live(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (h *HealthHandler) Ready(c *gin.Context) {
	if err := h.pool.Ping(c.Request.Context()); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "error", "database": "unavailable"})
		return
	}

	// The default environment's gateway: on APISIX whether it answers, on
	// the FuseOne Gateway how its data planes are. The gateway-api is ready
	// either way: the console works while the gateway is down.
	gateway := "unhealthy"
	if client, err := h.registry.GetClient(c.Request.Context(), uuid.Nil); err == nil {
		gateway = client.GatewayStatus(c.Request.Context())
	}

	c.JSON(http.StatusOK, readyBody(gateway))
}

// readyBody is /health/ready's answer once the database is up. "apisix"
// is the field it told before "gateway" (ok or unavailable), kept while
// probes and scripts move to "gateway".
func readyBody(gateway string) gin.H {
	legacy := "ok"
	if gateway == "unhealthy" {
		legacy = "unavailable"
	}
	return gin.H{
		"status":   "ok",
		"database": "ok",
		"gateway":  gateway,
		"apisix":   legacy,
	}
}
