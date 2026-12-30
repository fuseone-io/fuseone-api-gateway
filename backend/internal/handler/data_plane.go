// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// DataPlaneStore is the data plane registry (DataPlaneRepository).
type DataPlaneStore interface {
	List(ctx context.Context, env uuid.UUID) ([]repository.DataPlane, error)
	Revoke(ctx context.Context, env uuid.UUID, name string) ([]string, error)
}

// Revisions reads an environment's configuration revision.
type Revisions interface {
	Revision(ctx context.Context, env uuid.UUID) (int64, error)
}

// CapabilityReader reads the capability view of an environment's data
// planes (repository.StreamRepository).
type CapabilityReader interface {
	Capabilities(ctx context.Context, env uuid.UUID) (*repository.CapabilityView, error)
}

// DataPlaneHandler shows the fuseone-gw data planes of an environment and
// revokes them. Issuing one needs the control plane's CA key, which stays
// offline: that is `control-plane dp issue`, never the console.
type DataPlaneHandler struct {
	store     DataPlaneStore
	revisions Revisions
	envOf     func(context.Context, uuid.UUID) (uuid.UUID, error)
	audit     Auditor
	caps      CapabilityReader
}

func NewDataPlaneHandler(store DataPlaneStore, revisions Revisions,
	envOf func(context.Context, uuid.UUID) (uuid.UUID, error), audit Auditor) *DataPlaneHandler {
	return &DataPlaneHandler{store: store, revisions: revisions, envOf: envOf, audit: audit}
}

func (h *DataPlaneHandler) env(c *gin.Context) (uuid.UUID, bool) {
	env, err := h.envOf(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("ENVIRONMENT_ERROR", err.Error()))
		return uuid.Nil, false
	}
	return env, true
}

// WithCapabilities serves the capability view from caps.
func (h *DataPlaneHandler) WithCapabilities(caps CapabilityReader) *DataPlaneHandler {
	h.caps = caps
	return h
}

// Capabilities answers, for the environment, what each data plane's live
// streams were sent and confirmed applying, across control plane
// replicas. A registry that cannot be read answers unknown; no internal
// error is told.
func (h *DataPlaneHandler) Capabilities(c *gin.Context) {
	env, err := h.envOf(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("ENVIRONMENT_ERROR", "environment unavailable"))
		return
	}
	view, err := h.caps.Capabilities(c.Request.Context(), env)
	if err != nil {
		_ = c.Error(err)
		view = repository.UnavailableCapabilities(time.Now().UTC())
	}
	c.JSON(http.StatusOK, model.NewDataResponse(view))
}

// List answers the environment's revision and its data planes.
func (h *DataPlaneHandler) List(c *gin.Context) {
	env, ok := h.env(c)
	if !ok {
		return
	}
	dps, err := h.store.List(c.Request.Context(), env)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	rev, err := h.revisions.Revision(c.Request.Context(), env)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	if dps == nil {
		dps = []repository.DataPlane{}
	}
	c.JSON(http.StatusOK, model.NewDataResponse(gin.H{"revision": rev, "data_planes": dps}))
}

// Revoke revokes data plane :name: its stream ends at once and its
// certificate is refused from then on.
func (h *DataPlaneHandler) Revoke(c *gin.Context) {
	env, ok := h.env(c)
	if !ok {
		return
	}
	name := c.Param("name")
	serials, err := h.store.Revoke(c.Request.Context(), env, name)
	if err != nil {
		h.audit.LogError(c, "REVOKE", "data_plane", &name, "", err.Error())
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	if len(serials) == 0 {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "no active data plane named "+name))
		return
	}
	h.audit.LogSuccess(c, "REVOKE", "data_plane", &name, fmt.Sprintf(`{"serials":%q}`, serials))
	c.JSON(http.StatusOK, model.NewDataResponse(gin.H{"revoked": name, "serials": serials}))
}
