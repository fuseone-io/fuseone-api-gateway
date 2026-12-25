// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/service"
)

// GeoipSettingsStore keeps the GeoIP settings (repository.GeoipRepository).
type GeoipSettingsStore interface {
	Settings(ctx context.Context) (repository.GeoipSettings, error)
	SaveSettings(ctx context.Context, s repository.GeoipSettings, withKey bool) error
	Current(ctx context.Context) (*repository.GeoipDatabase, error)
}

// GeoipRefresher downloads the database now (service.GeoipUpdater).
type GeoipRefresher interface {
	Check(ctx context.Context, force bool) (bool, error)
}

// GeoipHandler sets up the GeoIP database the control plane downloads from
// MaxMind and streams to every data plane.
type GeoipHandler struct {
	store   GeoipSettingsStore
	refresh GeoipRefresher
	sealer  *sealing.Sealer
	audit   Auditor
}

func NewGeoipHandler(store GeoipSettingsStore, refresh GeoipRefresher, sealer *sealing.Sealer, audit Auditor) *GeoipHandler {
	return &GeoipHandler{store: store, refresh: refresh, sealer: sealer, audit: audit}
}

var maxMindAccount = regexp.MustCompile(`^[0-9]{1,12}$`)

type geoipSettingsView struct {
	repository.GeoipSettings
	LicenseKeySet bool `json:"license_key_set"`
}

func (h *GeoipHandler) view(c *gin.Context) (gin.H, bool) {
	s, err := h.store.Settings(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return nil, false
	}
	cur, err := h.store.Current(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return nil, false
	}
	return gin.H{
		"settings": geoipSettingsView{GeoipSettings: s, LicenseKeySet: s.LicenseKey != ""},
		"database": cur,
		"editions": service.GeoipEditions,
		// whether a license key can be kept (GATEWAY_CONFIG_KEY is set)
		"sealing": h.sealer != nil,
	}, true
}

// Get answers the settings (never the license key) and the database in use.
func (h *GeoipHandler) Get(c *gin.Context) {
	if v, ok := h.view(c); ok {
		c.JSON(http.StatusOK, model.NewDataResponse(v))
	}
}

// Update stores the settings; a license key given is sealed, none keeps
// the one stored.
func (h *GeoipHandler) Update(c *gin.Context) {
	var req struct {
		Enabled      bool   `json:"enabled"`
		Edition      string `json:"edition"`
		AccountID    string `json:"account_id"`
		LicenseKey   string `json:"license_key"`
		RefreshHours int    `json:"refresh_hours"`
	}
	bad := func(msg string) {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("VALIDATION_ERROR", msg))
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		bad("invalid request body")
		return
	}
	req.AccountID = strings.TrimSpace(req.AccountID)
	req.LicenseKey = strings.TrimSpace(req.LicenseKey)
	switch {
	case !slices.Contains(service.GeoipEditions, req.Edition):
		bad("edition must be one of " + strings.Join(service.GeoipEditions, ", "))
		return
	case req.AccountID != "" && !maxMindAccount.MatchString(req.AccountID):
		bad("the MaxMind account ID is a number")
		return
	case req.RefreshHours < 1 || req.RefreshHours > 720:
		bad("refresh_hours must be 1 to 720")
		return
	case req.LicenseKey != "" && h.sealer == nil:
		bad("the license key is kept sealed: set GATEWAY_CONFIG_KEY on the gateway-api and the control plane")
		return
	}
	current, err := h.store.Settings(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	if req.Enabled && (req.AccountID == "" || (req.LicenseKey == "" && current.LicenseKey == "")) {
		bad("downloads need a MaxMind account ID and license key")
		return
	}
	s := repository.GeoipSettings{Enabled: req.Enabled, Edition: req.Edition, AccountID: req.AccountID,
		RefreshHours: req.RefreshHours}
	if req.LicenseKey != "" {
		if s.LicenseKey, err = h.sealer.Seal(req.LicenseKey); err != nil {
			c.JSON(http.StatusInternalServerError, model.NewErrorResponse("SEAL_ERROR", err.Error()))
			return
		}
	}
	if err := h.store.SaveSettings(c.Request.Context(), s, req.LicenseKey != ""); err != nil {
		h.audit.LogError(c, "UPDATE", "geoip", nil, "", auditError(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("STORE_ERROR", err.Error()))
		return
	}
	summary, _ := json.Marshal(gin.H{"enabled": s.Enabled, "edition": s.Edition, "account_id": s.AccountID,
		"refresh_hours": s.RefreshHours, "license_key_changed": req.LicenseKey != ""})
	h.audit.LogSuccess(c, "UPDATE", "geoip", nil, string(summary))
	h.Get(c)
}

// Refresh downloads the database now if MaxMind has a newer one.
func (h *GeoipHandler) Refresh(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Minute)
	defer cancel()
	changed, err := h.refresh.Check(ctx, true)
	if err != nil {
		h.audit.LogError(c, "REFRESH", "geoip", nil, "", auditError(err))
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("GEOIP_DOWNLOAD_FAILED", err.Error()))
		return
	}
	h.audit.LogSuccess(c, "REFRESH", "geoip", nil, "")
	v, ok := h.view(c)
	if !ok {
		return
	}
	v["changed"] = changed
	c.JSON(http.StatusOK, model.NewDataResponse(v))
}
