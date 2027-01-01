// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

// RegisterPlanSubscriptionRoutes serves subscriptions and their keys on
// g. Each names its environment: access never follows from another one.
func RegisterPlanSubscriptionRoutes(g *gin.RouterGroup, h *PlanHandler) {
	read := middleware.RequirePermission("plan_subscriptions:read")
	write := middleware.RequirePermission("plan_subscriptions:write")
	keys := middleware.RequirePermission("plan_keys:write")
	g.GET("/plan-subscriptions", read, h.listSubscriptions)
	g.POST("/plan-subscriptions", write, h.requestSubscription)
	g.GET("/plan-subscriptions/:id", read, h.getSubscription)
	for _, action := range []string{service.SubscriptionApprove, service.SubscriptionReject,
		service.SubscriptionPause, service.SubscriptionResume, service.SubscriptionClose} {
		g.POST("/plan-subscriptions/:id/"+action, write, h.decideSubscription(action))
	}
	g.GET("/plan-subscriptions/:id/keys", read, h.listKeys)
	g.POST("/plan-subscriptions/:id/keys", keys, h.issueKey)
	g.POST("/plan-keys/:id/revoke", keys, h.revokeKey)
}

// planEnvironment is the environment the request names, required.
func planEnvironment(c *gin.Context) (uuid.UUID, bool) {
	env := middleware.GetEnvironmentID(c)
	if env == uuid.Nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("ENVIRONMENT_REQUIRED",
			"X-Environment-ID is required: a subscription belongs to one environment"))
		return uuid.Nil, false
	}
	return env, true
}

// subscription is the subscription the path names, in the request's
// environment: one of another environment is not found.
func (h *PlanHandler) subscription(c *gin.Context) (*model.PlanSubscription, bool) {
	env, ok := planEnvironment(c)
	if !ok {
		return nil, false
	}
	id, ok := planPathUUID(c, "id")
	if !ok {
		return nil, false
	}
	s, err := h.plans.GetSubscription(c.Request.Context(), id)
	if err == nil && s.EnvironmentID != env {
		err = repository.ErrPlanNotFound
	}
	if err != nil {
		h.planFailure(c, err)
		return nil, false
	}
	return s, true
}

func (h *PlanHandler) answerSubscription(c *gin.Context, status int, s *model.PlanSubscription) {
	setPlanETag(c, s.Version)
	c.JSON(status, gin.H{"data": s})
}

func queryUUID(q url.Values, name string) (*uuid.UUID, bool) {
	v, present := q[name]
	if !present {
		return nil, true
	}
	if len(v) != 1 {
		return nil, false
	}
	id, err := uuid.Parse(v[0])
	if err != nil || id.String() != v[0] {
		return nil, false
	}
	return &id, true
}

func (h *PlanHandler) listSubscriptions(c *gin.Context) {
	env, ok := planEnvironment(c)
	if !ok {
		return
	}
	q, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		planBadRequest(c, "invalid query string")
		return
	}
	f := repository.SubscriptionFilter{Environment: env}
	for name, dest := range map[string]**uuid.UUID{"api_id": &f.API, "plan_id": &f.Plan, "application_id": &f.Application} {
		id, ok := queryUUID(q, name)
		if !ok {
			planBadRequest(c, "invalid "+name)
			return
		}
		*dest = id
	}
	if status, present := q["status"]; present {
		switch {
		case len(status) != 1:
			planBadRequest(c, "invalid status")
			return
		case status[0] == model.PlanSubscriptionPending, status[0] == model.PlanSubscriptionAccepted,
			status[0] == model.PlanSubscriptionPaused, status[0] == model.PlanSubscriptionRejected,
			status[0] == model.PlanSubscriptionClosed:
			f.Status = status[0]
		default:
			planBadRequest(c, "invalid status")
			return
		}
	}
	list, err := h.plans.ListSubscriptions(c.Request.Context(), f)
	if err != nil {
		h.planFailure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": list})
}

func (h *PlanHandler) requestSubscription(c *gin.Context) {
	env, ok := planEnvironment(c)
	if !ok {
		return
	}
	var body struct {
		PlanID        *uuid.UUID `json:"plan_id"`
		ApplicationID *uuid.UUID `json:"application_id"`
		StartsAt      *time.Time `json:"starts_at"`
		EndsAt        *time.Time `json:"ends_at"`
		Comment       string     `json:"comment"`
	}
	if err := json.NewDecoder(c.Request.Body).Decode(&body); err != nil {
		planBadRequest(c, "expected one JSON object")
		return
	}
	if body.PlanID == nil || body.ApplicationID == nil {
		planBadRequest(c, "plan_id and application_id are required")
		return
	}
	fields := map[string]any{"plan_id": *body.PlanID, "application_id": *body.ApplicationID, "environment_id": env}
	s, err := h.plans.RequestSubscription(c.Request.Context(), planActor(c), service.SubscriptionRequest{
		Plan: *body.PlanID, Application: *body.ApplicationID, Environment: env,
		StartsAt: body.StartsAt, EndsAt: body.EndsAt, Comment: body.Comment})
	if err != nil {
		h.refused(c, "subscription.request", "plan_subscription", nil, fields, h.planFailure(c, err))
		return
	}
	fields["status"] = s.Status
	h.logged(c, "subscription.request", "plan_subscription", s.ID.String(), fields)
	h.answerSubscription(c, http.StatusCreated, s)
}

func (h *PlanHandler) getSubscription(c *gin.Context) {
	if s, ok := h.subscription(c); ok {
		h.answerSubscription(c, http.StatusOK, s)
	}
}

func (h *PlanHandler) decideSubscription(action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		cur, ok := h.subscription(c)
		if !ok {
			return
		}
		version, ok := planIfMatch(c)
		if !ok {
			return
		}
		id := cur.ID.String()
		fields := map[string]any{"environment_id": cur.EnvironmentID, "plan_id": cur.PlanID}
		s, ended, err := h.plans.DecideSubscriptionEnding(c.Request.Context(), planActor(c), cur.ID, version, action)
		if err != nil {
			h.refused(c, "subscription."+action, "plan_subscription", &id, fields, h.planFailure(c, err))
			return
		}
		if ended.RevokedKeys > 0 || action == service.SubscriptionClose || action == service.SubscriptionReject {
			fields["revoked_keys"] = ended.RevokedKeys
		}
		h.logged(c, "subscription."+action, "plan_subscription", id, fields)
		h.answerSubscription(c, http.StatusOK, s)
	}
}

func (h *PlanHandler) listKeys(c *gin.Context) {
	s, ok := h.subscription(c)
	if !ok {
		return
	}
	keys, err := h.plans.ListKeys(c.Request.Context(), s.ID)
	if err != nil {
		h.planFailure(c, err)
		return
	}
	if keys == nil {
		keys = []model.PlanKey{}
	}
	c.JSON(http.StatusOK, gin.H{"data": keys})
}

func (h *PlanHandler) issueKey(c *gin.Context) {
	cur, ok := h.subscription(c)
	if !ok {
		return
	}
	version, ok := planIfMatch(c)
	if !ok {
		return
	}
	var body struct {
		Rotate       bool       `json:"rotate"`
		GraceSeconds *int64     `json:"grace_seconds"`
		ExpiresAt    *time.Time `json:"expires_at"`
	}
	if c.Request.ContentLength != 0 {
		if err := json.NewDecoder(c.Request.Body).Decode(&body); err != nil {
			planBadRequest(c, "expected one JSON object")
			return
		}
	}
	o := service.PlanKeyOptions{Rotate: body.Rotate, ExpiresAt: body.ExpiresAt}
	if body.GraceSeconds != nil {
		if *body.GraceSeconds < 0 || *body.GraceSeconds > int64(service.PlanKeyMaxGrace/time.Second) {
			planBadRequest(c, "grace_seconds: between 0 and 604800")
			return
		}
		g := time.Duration(*body.GraceSeconds) * time.Second
		o.Grace = &g
	}
	id := cur.ID.String()
	fields := map[string]any{"environment_id": cur.EnvironmentID, "rotate": body.Rotate}
	issued, err := h.plans.IssueKey(c.Request.Context(), planActor(c), cur.ID, version, o)
	if errors.Is(err, service.ErrPlanKeyExists) {
		h.refused(c, "plan_key.issue", "plan_subscription", &id, fields, err.Error())
		c.JSON(http.StatusConflict, model.NewErrorResponse("KEY_EXISTS", err.Error()))
		return
	}
	if err != nil {
		h.refused(c, "plan_key.issue", "plan_subscription", &id, fields, h.planFailure(c, err))
		return
	}
	// What is recorded of an issuance: never the token, its verifier or hint.
	fields["key_id"], fields["replaced_keys"] = issued.Key.ID, issued.Replaced
	h.logged(c, "plan_key.issue", "plan_subscription", id, fields)
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	setPlanETag(c, issued.SubscriptionVersion)
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"key": issued.Key, "token": issued.Token}})
}

func (h *PlanHandler) revokeKey(c *gin.Context) {
	env, ok := planEnvironment(c)
	if !ok {
		return
	}
	keyID, ok := planPathUUID(c, "id")
	if !ok {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if c.Request.ContentLength != 0 {
		if err := json.NewDecoder(c.Request.Body).Decode(&body); err != nil {
			planBadRequest(c, "expected one JSON object")
			return
		}
	}
	k, err := h.plans.GetKey(c.Request.Context(), keyID)
	if err == nil {
		var s *model.PlanSubscription
		s, err = h.plans.GetSubscription(c.Request.Context(), k.SubscriptionID)
		if err == nil && s.EnvironmentID != env {
			err = repository.ErrPlanNotFound
		}
	}
	if err != nil {
		h.planFailure(c, err)
		return
	}
	id := keyID.String()
	fields := map[string]any{"environment_id": env, "subscription_id": k.SubscriptionID,
		"already_revoked": k.RevokedAt != nil}
	revoked, err := h.plans.RevokeKey(c.Request.Context(), planActor(c), keyID, body.Reason)
	if err != nil {
		h.refused(c, "plan_key.revoke", "plan_key", &id, fields, h.planFailure(c, err))
		return
	}
	h.logged(c, "plan_key.revoke", "plan_key", id, fields)
	c.JSON(http.StatusOK, gin.H{"data": revoked})
}
