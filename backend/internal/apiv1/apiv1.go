// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package apiv1 serves /api/v1: the admin API's versioned contract, for
// automation (api/openapi/v1.yaml). It serves the console's handlers, with
// what a contract needs on top: the environment a request names must
// exist, a refusal of the gateway is the client's error, and a failure of
// the server tells no more than that.
package apiv1

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/api/openapi"
	"github.com/fuseone/api-gateway/internal/handler"
	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

// Deps are what /api/v1 serves from.
type Deps struct {
	Auth     *handler.AuthHandler
	Tokens   *handler.APITokenHandler
	Accounts *handler.ServiceAccountHandler
	APIs     *handler.ApiDefinitionHandler
	Plans    *handler.PlanHandler
	Envs     repository.EnvironmentQuerier
	Registry *service.APISIXClientRegistry
	Audit    handler.Auditor
	Logger   *zap.Logger
}

// gatewayResources are the gateway's resources under /gateway: the path,
// the kind the gateway stores and the permission they are read and
// written with (as under /api).
var gatewayResources = []struct{ path, kind, permission string }{
	{"routes", "routes", "routes"},
	{"services", "services", "services"},
	{"upstreams", "upstreams", "upstreams"},
	{"consumers", "consumers", "consumers"},
	{"consumer-groups", "consumer_groups", "consumers"},
	{"ssls", "ssls", "ssl"},
	{"plugin-configs", "plugin_configs", "plugins"},
	{"stream-routes", "stream_routes", "stream_routes"},
}

// Mount serves /api/v1 on r: its contract to anyone, the rest behind auth.
func Mount(r *gin.Engine, auth gin.HandlerFunc, d Deps) {
	logger := d.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	r.GET("/api/v1/openapi.yaml", func(c *gin.Context) {
		c.Data(http.StatusOK, "application/yaml; charset=utf-8", openapi.V1)
	})

	v1 := r.Group("/api/v1", HideServerErrors(logger), auth, environment(d.Envs, logger))
	v1.GET("/auth/me", d.Auth.Me)
	handler.RegisterAPITokenRoutes(v1, d.Tokens.Versioned())
	handler.RegisterServiceAccountRoutes(v1, d.Accounts.Versioned())

	envs := environments{repo: d.Envs, logger: logger}
	v1.GET("/environments", envs.list)
	v1.GET("/environments/:id", envs.get)

	apis := v1.Group("/apis")
	definitions := d.APIs.Versioned()
	apis.GET("", middleware.RequirePermission("apis:read"), listParameters, definitions.List)
	apis.POST("", middleware.RequirePermission("apis:write"), definitions.Create)
	apis.GET("/:id", middleware.RequirePermission("apis:read"), definitions.Get)
	apis.PUT("/:id", middleware.RequirePermission("apis:write"), definitions.Update)
	apis.DELETE("/:id", middleware.RequirePermission("apis:write"), definitions.Delete)
	apis.POST("/:id/deploy", middleware.RequirePermission("apis:write"), definitions.Deploy)
	apis.GET("/:id/deployments", middleware.RequirePermission("apis:read"), definitions.ListDeployments)
	// The client names a definition by its slug, to converge on it.
	apis.GET("/by-slug/:slug", middleware.RequirePermission("apis:read"), definitions.GetBySlug)
	apis.PUT("/by-slug/:slug", middleware.RequirePermission("apis:write"), definitions.UpsertBySlug)
	// An API's plans, and the applications that subscribe to them.
	handler.RegisterPlanRoutes(v1, d.Plans)
	handler.RegisterPlanSubscriptionRoutes(v1, d.Plans)
	handler.RegisterAdhesionRoutes(v1, d.APIs, d.Plans)

	for _, res := range gatewayResources {
		h := handler.NewAPISIXResourceHandler(d.Registry, d.Audit, res.kind).Versioned(logger)
		read := middleware.RequirePermission(res.permission + ":read")
		write := middleware.RequirePermission(res.permission + ":write")
		g := v1.Group("/gateway/" + res.path)
		g.GET("", read, h.List)
		g.POST("", write, h.Create)
		g.GET("/:id", read, h.Get)
		g.PUT("/:id", write, h.Update)
		g.PATCH("/:id", write, h.Patch)
		g.DELETE("/:id", write, h.Delete)
	}
}

// environment sets the environment a request names in X-Environment-ID,
// which must be one: an automation never writes the default environment
// by mistake. Without the header, the default environment is meant.
func environment(envs repository.EnvironmentQuerier, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.Request.Header.Values("X-Environment-ID")
		if len(header) == 0 {
			c.Next()
			return
		}
		id, valid := singleUUID(header)
		if !valid {
			c.AbortWithStatusJSON(http.StatusBadRequest,
				model.NewErrorResponse("INVALID_ENVIRONMENT", "X-Environment-ID must be an environment ID"))
			return
		}
		env, err := envs.GetByID(c.Request.Context(), id)
		if err != nil {
			logger.Error("reading the environment of a request", zap.Error(err))
			c.AbortWithStatusJSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Internal error"))
			return
		}
		if env == nil {
			c.AbortWithStatusJSON(http.StatusNotFound,
				model.NewErrorResponse("ENVIRONMENT_NOT_FOUND", "environment not found"))
			return
		}
		c.Set(middleware.EnvironmentIDKey, id)
		c.Next()
	}
}

// environments reads the environments: every authenticated caller may, as
// under /api, since requests name them.
type environments struct {
	repo   repository.EnvironmentQuerier
	logger *zap.Logger
}

func (e environments) list(c *gin.Context) {
	list, err := e.repo.List(c.Request.Context())
	if err != nil {
		e.logger.Error("listing environments", zap.Error(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Internal error"))
		return
	}
	if list == nil {
		list = []model.Environment{}
	}
	c.JSON(http.StatusOK, model.NewDataResponse(list))
}

func (e environments) get(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "invalid environment ID"))
		return
	}
	env, err := e.repo.GetByID(c.Request.Context(), id)
	if err != nil {
		e.logger.Error("reading an environment", zap.Error(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Internal error"))
		return
	}
	if env == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "environment not found"))
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(env))
}
