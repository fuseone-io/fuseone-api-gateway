// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

// PermissionPlanOpenAccess opens access without a decision: a plan that
// accepts subscriptions at once (validation auto), or a keyless plan,
// published, that admits calls without a subscription. Like deciding
// subscriptions and issuing keys, it is granted apart from editing plans.
const PermissionPlanOpenAccess = "plan_open_access:write"

// PlanHandler serves plans and applications under /api/v1.
type PlanHandler struct {
	plans  *service.PlanService
	apis   *repository.ApiDefinitionRepository
	audit  Auditor
	logger *zap.Logger
}

func NewPlanHandler(plans *service.PlanService, apis *repository.ApiDefinitionRepository, audit Auditor,
	logger *zap.Logger) *PlanHandler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &PlanHandler{plans: plans, apis: apis, audit: audit, logger: logger}
}

// RegisterPlanRoutes serves an API's plans and the applications on g.
func RegisterPlanRoutes(g *gin.RouterGroup, h *PlanHandler) {
	read, write := middleware.RequirePermission("plans:read"), middleware.RequirePermission("plans:write")
	g.GET("/apis/:id/plans", read, h.listPlans)
	g.POST("/apis/:id/plans", write, h.createPlan)
	g.GET("/apis/:id/plans/:plan_id", read, h.getPlan)
	g.PATCH("/apis/:id/plans/:plan_id", write, h.patchPlan)
	g.DELETE("/apis/:id/plans/:plan_id", write, h.deletePlan)
	g.POST("/apis/:id/plans/:plan_id/publish", write, h.publishPlan)
	g.POST("/apis/:id/plans/:plan_id/deprecate", write, h.deprecatePlan)
	g.POST("/apis/:id/plans/:plan_id/close", write, h.closePlan)
	g.POST("/apis/:id/plans/:plan_id/revisions", write, h.freezePlan)
	g.PUT("/apis/by-slug/:slug/plans/:plan_slug", write, h.upsertPlan)

	aread, awrite := middleware.RequirePermission("applications:read"), middleware.RequirePermission("applications:write")
	g.GET("/applications", aread, h.listApplications)
	g.POST("/applications", awrite, h.createApplication)
	g.GET("/applications/:id", aread, h.getApplication)
	g.PATCH("/applications/:id", awrite, h.patchApplication)
	g.POST("/applications/:id/archive", awrite, h.archiveApplication)
	g.PUT("/applications/by-slug/:slug", awrite, h.upsertApplication)
}

// ---- versions

func setPlanETag(c *gin.Context, version int64) {
	c.Header("ETag", fmt.Sprintf(`"%d"`, version))
}

var planStrongVersion = regexp.MustCompile(`^"([0-9]{1,18})"$`)

// ifMatch is the version If-Match names. Without the header the request
// is refused with 428; with one that names no version, with 412.
func planIfMatch(c *gin.Context) (int64, bool) {
	v, present, ok := planOptionalIfMatch(c)
	if !present {
		c.JSON(http.StatusPreconditionRequired, model.NewErrorResponse("PRECONDITION_REQUIRED",
			"If-Match is required, with the resource's current ETag"))
		return 0, false
	}
	return v, ok
}

// optionalIfMatch reads If-Match if present. A value that names no
// version is answered with 412.
func planOptionalIfMatch(c *gin.Context) (version int64, present, ok bool) {
	values := c.Request.Header.Values("If-Match")
	if len(values) == 0 {
		return 0, false, true
	}
	m := planStrongVersion.FindStringSubmatch(values[0])
	if len(values) != 1 || m == nil {
		planVersionMismatch(c)
		return 0, true, false
	}
	// A strong comparison: "01" is not the ETag "1".
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || strconv.FormatInt(n, 10) != m[1] {
		planVersionMismatch(c)
		return 0, true, false
	}
	return n, true, true
}

func planVersionMismatch(c *gin.Context) {
	c.JSON(http.StatusPreconditionFailed, model.NewErrorResponse("VERSION_MISMATCH",
		"If-Match is not the current ETag: read the resource again"))
}

// ---- errors

// planFailure answers err, and returns its message for the audit log.
func (h *PlanHandler) planFailure(c *gin.Context, err error) string {
	var bad *service.PlanInvalidError
	var conflict *repository.PlanConflictError
	var state *repository.PlanStateError
	switch {
	case errors.As(err, &bad):
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_FIELD", bad.Error()))
	case errors.Is(err, repository.ErrPlanNotFound):
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "not found"))
	case errors.Is(err, repository.ErrPlanVersion):
		planVersionMismatch(c)
	case service.IsPlanSnapshotTooLarge(err):
		planSnapshotTooLarge(c)
	case errors.As(err, &conflict):
		c.JSON(http.StatusConflict, model.NewErrorResponse("CONFLICT", conflict.Error()))
	case errors.As(err, &state):
		c.JSON(http.StatusConflict, model.NewErrorResponse("INVALID_STATE", state.Error()))
	default:
		h.logger.Error("plans", zap.Error(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Internal error"))
		return "internal error"
	}
	return err.Error()
}

// planSnapshotTooLarge answers a write refused by the plans budget of its
// environment: a conflict with what the environment holds already.
func planSnapshotTooLarge(c *gin.Context) {
	c.JSON(http.StatusConflict, model.NewErrorResponse(repository.PlanSnapshotTooLargeCode,
		repository.ErrPlanSnapshotTooLarge.Error()))
}

func planBadRequest(c *gin.Context, message string) {
	c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", message))
}

func planOpenAccessRefused(c *gin.Context) {
	c.JSON(http.StatusForbidden, model.NewErrorResponse("FORBIDDEN",
		"Opening access without a decision needs "+PermissionPlanOpenAccess))
}

func planPathUUID(c *gin.Context, name string) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param(name))
	if err != nil || c.Param(name) != id.String() {
		planBadRequest(c, "invalid "+name)
		return uuid.Nil, false
	}
	return id, true
}

func planActor(c *gin.Context) uuid.UUID {
	id, _ := middleware.GetUserID(c)
	return id
}

// details is the audit record of a change: never a key or its verifier.
func planAuditDetails(fields map[string]any) string {
	b, _ := json.Marshal(fields)
	return string(b)
}

func (h *PlanHandler) logged(c *gin.Context, action, kind, id string, fields map[string]any) {
	if h.audit != nil {
		h.audit.LogSuccess(c, action, kind, &id, planAuditDetails(fields))
	}
}

func (h *PlanHandler) refused(c *gin.Context, action, kind string, id *string, fields map[string]any, reason string) {
	if h.audit != nil {
		h.audit.LogError(c, action, kind, id, planAuditDetails(fields), reason)
	}
}

// ---- plans

// api is the API definition the path names, or an answer of 404.
func (h *PlanHandler) api(c *gin.Context) (uuid.UUID, bool) {
	id, ok := planPathUUID(c, "id")
	if !ok {
		return uuid.Nil, false
	}
	def, err := h.apis.GetByID(c.Request.Context(), id)
	if err != nil {
		h.planFailure(c, err)
		return uuid.Nil, false
	}
	if def == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API not found"))
		return uuid.Nil, false
	}
	return id, true
}

// plan is the plan the path names, of the API it names.
func (h *PlanHandler) plan(c *gin.Context) (*model.Plan, bool) {
	api, ok := planPathUUID(c, "id")
	if !ok {
		return nil, false
	}
	id, ok := planPathUUID(c, "plan_id")
	if !ok {
		return nil, false
	}
	p, err := h.plans.GetPlan(c.Request.Context(), id)
	if err == nil && p.APIDefinitionID != api {
		err = repository.ErrPlanNotFound
	}
	if err != nil {
		h.planFailure(c, err)
		return nil, false
	}
	return p, true
}

func (h *PlanHandler) answerPlan(c *gin.Context, status int, p *model.Plan) {
	// What is answered, version and ETag included, is one read of the plan
	// with where it is served.
	served, err := h.plans.GetServedPlan(c.Request.Context(), p.ID)
	if err != nil {
		h.planFailure(c, err)
		return
	}
	setPlanETag(c, served.Version)
	c.JSON(status, gin.H{"data": served})
}

func (h *PlanHandler) listPlans(c *gin.Context) {
	api, ok := h.api(c)
	if !ok {
		return
	}
	list, err := h.plans.ListServedPlans(c.Request.Context(), api)
	if err != nil {
		h.planFailure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": list})
}

// planBody holds the fields a plan write may send.
type planBody struct {
	slug, name, description, security, validation *string
	characteristics                               *[]string
	position                                      *int
	draft                                         json.RawMessage
}

func bindPlan(c *gin.Context) (planBody, bool) {
	var b planBody
	var slug, name, description, security, validation string
	var characteristics []string
	var position int
	fields := map[string]any{"slug": &slug, "name": &name, "description": &description, "security": &security,
		"validation": &validation, "characteristics": &characteristics, "position": &position, "draft": &b.draft}
	raw := map[string]json.RawMessage{}
	body, err := c.GetRawData()
	if err == nil {
		err = json.Unmarshal(body, &raw)
	}
	if err != nil || raw == nil {
		planBadRequest(c, "expected one JSON object")
		return b, false
	}
	for key, dest := range fields {
		v, present := raw[key]
		if !present {
			continue
		}
		if string(v) == "null" || json.Unmarshal(v, dest) != nil {
			planBadRequest(c, "invalid "+key)
			return b, false
		}
		switch key {
		case "slug":
			b.slug = &slug
		case "name":
			b.name = &name
		case "description":
			b.description = &description
		case "security":
			b.security = &security
		case "validation":
			b.validation = &validation
		case "characteristics":
			b.characteristics = &characteristics
		case "position":
			b.position = &position
		}
	}
	return b, true
}

func planStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (h *PlanHandler) createPlan(c *gin.Context) {
	api, ok := h.api(c)
	if !ok {
		return
	}
	b, ok := bindPlan(c)
	if !ok {
		return
	}
	if b.slug == nil || b.name == nil || b.security == nil {
		planBadRequest(c, "slug, name and security are required")
		return
	}
	fields := map[string]any{"api_id": api, "slug": *b.slug, "security": *b.security, "validation": planStr(b.validation)}
	if planStr(b.validation) == "auto" && !middleware.HasPermission(c, PermissionPlanOpenAccess) {
		h.refused(c, "plan.create", "plan", nil, fields, "open access needs "+PermissionPlanOpenAccess)
		planOpenAccessRefused(c)
		return
	}
	in := service.PlanInput{Slug: *b.slug, Name: *b.name, Description: planStr(b.description), Security: *b.security,
		Validation: planStr(b.validation), Draft: b.draft}
	if b.characteristics != nil {
		in.Characteristics = *b.characteristics
	}
	if b.position != nil {
		in.Position = *b.position
	}
	p, err := h.plans.CreatePlan(c.Request.Context(), planActor(c), api, in)
	if err != nil {
		h.refused(c, "plan.create", "plan", nil, fields, h.planFailure(c, err))
		return
	}
	h.logged(c, "plan.create", "plan", p.ID.String(), fields)
	h.answerPlan(c, http.StatusCreated, p)
}

func (h *PlanHandler) getPlan(c *gin.Context) {
	if p, ok := h.plan(c); ok {
		h.answerPlan(c, http.StatusOK, p)
	}
}

func (h *PlanHandler) patchPlan(c *gin.Context) {
	cur, ok := h.plan(c)
	if !ok {
		return
	}
	version, ok := planIfMatch(c)
	if !ok {
		return
	}
	b, ok := bindPlan(c)
	if !ok {
		return
	}
	if b.slug != nil || b.security != nil {
		planBadRequest(c, "slug and security are not changed")
		return
	}
	id := cur.ID.String()
	fields := map[string]any{"api_id": cur.APIDefinitionID}
	if b.validation != nil {
		fields["validation"] = *b.validation
	}
	if planStr(b.validation) == "auto" && cur.Validation != "auto" && !middleware.HasPermission(c, PermissionPlanOpenAccess) {
		h.refused(c, "plan.update", "plan", &id, fields, "open access needs "+PermissionPlanOpenAccess)
		planOpenAccessRefused(c)
		return
	}
	p, changed, err := h.plans.PatchPlan(c.Request.Context(), cur.ID, version, service.PlanPatch{Name: b.name,
		Description: b.description, Validation: b.validation, Characteristics: b.characteristics,
		Position: b.position, Draft: b.draft})
	if err != nil {
		h.refused(c, "plan.update", "plan", &id, fields, h.planFailure(c, err))
		return
	}
	if changed {
		h.logged(c, "plan.update", "plan", id, fields)
	}
	h.answerPlan(c, http.StatusOK, p)
}

func (h *PlanHandler) deletePlan(c *gin.Context) {
	cur, ok := h.plan(c)
	if !ok {
		return
	}
	version, ok := planIfMatch(c)
	if !ok {
		return
	}
	id := cur.ID.String()
	fields := map[string]any{"api_id": cur.APIDefinitionID, "slug": cur.Slug}
	if err := h.plans.DeleteStagedPlan(c.Request.Context(), cur.ID, version); err != nil {
		h.refused(c, "plan.delete", "plan", &id, fields, h.planFailure(c, err))
		return
	}
	h.logged(c, "plan.delete", "plan", id, fields)
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"message": "plan deleted"}})
}

func (h *PlanHandler) publishPlan(c *gin.Context) {
	cur, ok := h.plan(c)
	if !ok {
		return
	}
	version, ok := planIfMatch(c)
	if !ok {
		return
	}
	id := cur.ID.String()
	fields := map[string]any{"api_id": cur.APIDefinitionID, "security": cur.Security}
	if cur.Security == model.PlanSecurityKeyless && !middleware.HasPermission(c, PermissionPlanOpenAccess) {
		h.refused(c, "plan.publish", "plan", &id, fields, "open access needs "+PermissionPlanOpenAccess)
		planOpenAccessRefused(c)
		return
	}
	p, err := h.plans.PublishPlan(c.Request.Context(), planActor(c), cur.ID, version)
	if err != nil {
		h.refused(c, "plan.publish", "plan", &id, fields, h.planFailure(c, err))
		return
	}
	fields["revision"] = p.LatestRevision
	h.logged(c, "plan.publish", "plan", id, fields)
	h.answerPlan(c, http.StatusOK, p)
}

func (h *PlanHandler) deprecatePlan(c *gin.Context) {
	cur, ok := h.plan(c)
	if !ok {
		return
	}
	version, ok := planIfMatch(c)
	if !ok {
		return
	}
	id := cur.ID.String()
	fields := map[string]any{"api_id": cur.APIDefinitionID}
	p, err := h.plans.SetPlanStatus(c.Request.Context(), cur.ID, version, service.PlanActionDeprecate)
	if err != nil {
		h.refused(c, "plan.deprecate", "plan", &id, fields, h.planFailure(c, err))
		return
	}
	h.logged(c, "plan.deprecate", "plan", id, fields)
	h.answerPlan(c, http.StatusOK, p)
}

func (h *PlanHandler) closePlan(c *gin.Context) {
	cur, ok := h.plan(c)
	if !ok {
		return
	}
	version, ok := planIfMatch(c)
	if !ok {
		return
	}
	id := cur.ID.String()
	fields := map[string]any{"api_id": cur.APIDefinitionID}
	p, ended, err := h.plans.ClosePlan(c.Request.Context(), cur.ID, version)
	if err != nil {
		h.refused(c, "plan.close", "plan", &id, fields, h.planFailure(c, err))
		return
	}
	fields["closed_subscriptions"], fields["revoked_keys"] = ended.ClosedSubscriptions, ended.RevokedKeys
	h.logged(c, "plan.close", "plan", id, fields)
	h.answerPlan(c, http.StatusOK, p)
}

func (h *PlanHandler) freezePlan(c *gin.Context) {
	cur, ok := h.plan(c)
	if !ok {
		return
	}
	version, ok := planIfMatch(c)
	if !ok {
		return
	}
	id := cur.ID.String()
	fields := map[string]any{"api_id": cur.APIDefinitionID}
	rev, created, err := h.plans.FreezeRevision(c.Request.Context(), planActor(c), cur.ID, version)
	if err != nil {
		h.refused(c, "plan.revision", "plan", &id, fields, h.planFailure(c, err))
		return
	}
	if p, err := h.plans.GetPlan(c.Request.Context(), cur.ID); err == nil {
		setPlanETag(c, p.Version)
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		fields["revision"] = rev.Revision
		h.logged(c, "plan.revision", "plan", id, fields)
	}
	c.JSON(status, gin.H{"data": rev})
}

func (h *PlanHandler) upsertPlan(c *gin.Context) {
	slug := c.Param("slug")
	if !validPlanSlug(slug) || !validPlanSlug(c.Param("plan_slug")) {
		planBadRequest(c, "invalid slug")
		return
	}
	def, err := h.apis.GetBySlug(c.Request.Context(), slug)
	if err != nil {
		h.planFailure(c, err)
		return
	}
	if def == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API not found"))
		return
	}
	version, present, ok := planOptionalIfMatch(c)
	if !ok {
		return
	}
	b, ok := bindPlan(c)
	if !ok {
		return
	}
	if b.slug != nil {
		planBadRequest(c, "slug is set by the path only")
		return
	}
	if b.name == nil || b.security == nil {
		planBadRequest(c, "name and security are required")
		return
	}
	in := service.PlanUpsert{Slug: c.Param("plan_slug"), Name: *b.name, Description: planStr(b.description),
		Security: *b.security, Validation: planStr(b.validation), Draft: b.draft}
	if b.characteristics != nil {
		in.Characteristics = *b.characteristics
	}
	if b.position != nil {
		in.Position = *b.position
	}
	if in.Validation == "" {
		in.Validation = "manual"
	}
	fields := map[string]any{"api_id": def.ID, "slug": in.Slug, "validation": in.Validation}
	if in.Validation == "auto" && !middleware.HasPermission(c, PermissionPlanOpenAccess) {
		cur, err := h.plans.PlanBySlug(c.Request.Context(), def.ID, in.Slug)
		if err != nil && !errors.Is(err, repository.ErrPlanNotFound) {
			h.planFailure(c, err)
			return
		}
		if cur == nil || cur.Validation != "auto" {
			h.refused(c, "plan.update", "plan", nil, fields, "open access needs "+PermissionPlanOpenAccess)
			planOpenAccessRefused(c)
			return
		}
	}
	var match *int64
	if present {
		match = &version
	}
	p, created, changed, err := h.plans.UpsertPlan(c.Request.Context(), planActor(c), def.ID, in, match)
	if err != nil {
		h.refused(c, "plan.update", "plan", nil, fields, h.planFailure(c, err))
		return
	}
	status := http.StatusOK
	switch {
	case created:
		status = http.StatusCreated
		h.logged(c, "plan.create", "plan", p.ID.String(), fields)
	case changed:
		fields["revision"] = p.LatestRevision
		h.logged(c, "plan.update", "plan", p.ID.String(), fields)
	}
	h.answerPlan(c, status, p)
}

var planPathSlug = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,98}[a-z0-9])?$`)

func validPlanSlug(s string) bool { return planPathSlug.MatchString(s) }

// ---- applications

func (h *PlanHandler) answerApplication(c *gin.Context, status int, a *model.Application) {
	setPlanETag(c, a.Version)
	c.JSON(status, gin.H{"data": a})
}

type applicationBody struct {
	slug, name, description *string
}

func bindApplication(c *gin.Context) (applicationBody, bool) {
	var b applicationBody
	raw := map[string]json.RawMessage{}
	body, err := c.GetRawData()
	if err == nil {
		err = json.Unmarshal(body, &raw)
	}
	if err != nil || raw == nil {
		planBadRequest(c, "expected one JSON object")
		return b, false
	}
	for key, dest := range map[string]**string{"slug": &b.slug, "name": &b.name, "description": &b.description} {
		v, present := raw[key]
		if !present {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			planBadRequest(c, "invalid "+key)
			return b, false
		}
		*dest = &s
	}
	return b, true
}

func (h *PlanHandler) application(c *gin.Context) (*model.Application, bool) {
	id, ok := planPathUUID(c, "id")
	if !ok {
		return nil, false
	}
	a, err := h.plans.GetApplication(c.Request.Context(), id)
	if err != nil {
		h.planFailure(c, err)
		return nil, false
	}
	return a, true
}

func (h *PlanHandler) listApplications(c *gin.Context) {
	list, err := h.plans.ListApplications(c.Request.Context())
	if err != nil {
		h.planFailure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": list})
}

func (h *PlanHandler) createApplication(c *gin.Context) {
	b, ok := bindApplication(c)
	if !ok {
		return
	}
	if b.slug == nil || b.name == nil {
		planBadRequest(c, "slug and name are required")
		return
	}
	fields := map[string]any{"slug": *b.slug}
	actor := planActor(c)
	a, err := h.plans.CreateApplication(c.Request.Context(), actor, service.ApplicationInput{Slug: *b.slug,
		Name: *b.name, Description: planStr(b.description), Owner: actor})
	if err != nil {
		h.refused(c, "application.create", "application", nil, fields, h.planFailure(c, err))
		return
	}
	h.logged(c, "application.create", "application", a.ID.String(), fields)
	h.answerApplication(c, http.StatusCreated, a)
}

func (h *PlanHandler) getApplication(c *gin.Context) {
	if a, ok := h.application(c); ok {
		h.answerApplication(c, http.StatusOK, a)
	}
}

func (h *PlanHandler) patchApplication(c *gin.Context) {
	cur, ok := h.application(c)
	if !ok {
		return
	}
	version, ok := planIfMatch(c)
	if !ok {
		return
	}
	b, ok := bindApplication(c)
	if !ok {
		return
	}
	if b.slug != nil {
		planBadRequest(c, "slug is not changed")
		return
	}
	name, description := cur.Name, cur.Description
	if b.name != nil {
		name = *b.name
	}
	if b.description != nil {
		description = *b.description
	}
	id := cur.ID.String()
	if version == cur.Version && name == cur.Name && description == cur.Description {
		h.answerApplication(c, http.StatusOK, cur)
		return
	}
	a, err := h.plans.UpdateApplication(c.Request.Context(), cur.ID, version, name, description)
	if err != nil {
		h.refused(c, "application.update", "application", &id, nil, h.planFailure(c, err))
		return
	}
	h.logged(c, "application.update", "application", id, nil)
	h.answerApplication(c, http.StatusOK, a)
}

func (h *PlanHandler) archiveApplication(c *gin.Context) {
	cur, ok := h.application(c)
	if !ok {
		return
	}
	version, ok := planIfMatch(c)
	if !ok {
		return
	}
	id := cur.ID.String()
	a, ended, err := h.plans.ArchiveApplicationEnding(c.Request.Context(), cur.ID, version)
	if err != nil {
		h.refused(c, "application.archive", "application", &id, nil, h.planFailure(c, err))
		return
	}
	h.logged(c, "application.archive", "application", id, map[string]any{
		"closed_subscriptions": ended.ClosedSubscriptions, "revoked_keys": ended.RevokedKeys})
	h.answerApplication(c, http.StatusOK, a)
}

func (h *PlanHandler) upsertApplication(c *gin.Context) {
	slug := c.Param("slug")
	if !validPlanSlug(slug) {
		planBadRequest(c, "invalid slug")
		return
	}
	version, present, ok := planOptionalIfMatch(c)
	if !ok {
		return
	}
	b, ok := bindApplication(c)
	if !ok {
		return
	}
	if b.slug != nil {
		planBadRequest(c, "slug is set by the path only")
		return
	}
	if b.name == nil {
		planBadRequest(c, "name is required")
		return
	}
	var match *int64
	if present {
		match = &version
	}
	fields := map[string]any{"slug": slug}
	a, created, changed, err := h.plans.UpsertApplication(c.Request.Context(), planActor(c), slug, *b.name,
		planStr(b.description), match)
	if err != nil {
		h.refused(c, "application.update", "application", nil, fields, h.planFailure(c, err))
		return
	}
	status := http.StatusOK
	switch {
	case created:
		status = http.StatusCreated
		h.logged(c, "application.create", "application", a.ID.String(), fields)
	case changed:
		h.logged(c, "application.update", "application", a.ID.String(), fields)
	}
	h.answerApplication(c, status, a)
}
