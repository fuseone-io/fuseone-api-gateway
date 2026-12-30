// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/middleware"
)

// RegisterPortalRoutes registers the developer portal's routes. The catalog
// and registration are public. The developer's own routes need a session
// whose role holds portal:read, and portal:subscribe as well to ask for a
// subscription or issue a key; the handlers then check the account and
// that the subscription is the developer's.
func RegisterPortalRoutes(r gin.IRouter, h *PortalHandler, jwtSecret string) {
	public := r.Group("/api/portal")
	public.GET("/apis", h.ListAPIs)
	public.GET("/apis/:id", h.GetAPI)
	public.GET("/apis/:id/spec", h.GetSpec)
	public.POST("/register", h.Register)
	public.GET("/categories", h.GetCategories)
	public.GET("/stats", h.GetStats)

	private := r.Group("/api/portal", middleware.RequireAuth(jwtSecret), middleware.RequirePermission("portal:read"))
	private.GET("/my/profile", h.GetProfile)
	private.PUT("/my/profile", h.UpdateProfile)
	private.GET("/my/subscriptions", h.ListMySubscriptions)
	subscribe := middleware.RequirePermission("portal:subscribe")
	private.POST("/apis/:id/subscribe", subscribe, h.Subscribe)
	private.POST("/my/subscriptions/:id/key", subscribe, h.IssueKey)
}
