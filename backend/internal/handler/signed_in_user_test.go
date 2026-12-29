// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// The auth middleware sets the signed-in user as a uuid.UUID; the handlers
// that record an author read it from there.

func signedInAs(user uuid.UUID) gin.HandlerFunc {
	return func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) }
}

func testAuditor(t *testing.T) *middleware.AuditLogger {
	t.Helper()
	pool, _ := testdb.Pool(t)
	return middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop())
}

type recordingContacts struct {
	repository.NotificationContactQuerier
	created *model.NotificationContact
}

func (r *recordingContacts) Create(_ context.Context, c *model.NotificationContact) error {
	c.ID = uuid.New()
	r.created = c
	return nil
}

func TestCreateNotificationContactRecordsTheSignedInUser(t *testing.T) {
	user := uuid.New()
	repo := &recordingContacts{}
	h := NewNotificationContactHandler(repo, nil, testAuditor(t))
	r := gin.New()
	r.POST("/contacts", signedInAs(user), h.Create)

	w := credentialsRequest(t, r, "POST", "/contacts", gin.H{
		"name": "ops", "type": "webhook", "config": gin.H{"url": "https://hooks.example.com/ops"},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if repo.created.CreatedBy == nil || *repo.created.CreatedBy != user {
		t.Fatalf("created_by = %v, want %s", repo.created.CreatedBy, user)
	}
}

type recordingAlerts struct {
	repository.AlertQuerier
	created *model.AlertRule
	event   *model.AlertEvent
	firing  uuid.UUID
}

func (r *recordingAlerts) CreateRule(_ context.Context, rule *model.AlertRule) error {
	rule.ID = uuid.New()
	r.created = rule
	return nil
}

func (r *recordingAlerts) GetRule(_ context.Context, id uuid.UUID) (*model.AlertRule, error) {
	if id != r.firing {
		return nil, nil
	}
	return &model.AlertRule{ID: id, State: model.AlertStateFiring}, nil
}

func (r *recordingAlerts) UpdateRuleState(context.Context, uuid.UUID, string, *string) error {
	return nil
}

func (r *recordingAlerts) CreateEvent(_ context.Context, e *model.AlertEvent) error {
	r.event = e
	return nil
}

func TestCreateAlertRuleRecordsTheSignedInUser(t *testing.T) {
	user := uuid.New()
	repo := &recordingAlerts{}
	h := NewAlertHandler(repo, testAuditor(t))
	r := gin.New()
	r.POST("/rules", signedInAs(user), h.CreateRule)

	w := credentialsRequest(t, r, "POST", "/rules", gin.H{
		"name": "errors", "rule_type": "error_rate", "threshold": 5,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if repo.created.CreatedBy == nil || *repo.created.CreatedBy != user {
		t.Fatalf("created_by = %v, want %s", repo.created.CreatedBy, user)
	}
}

func TestAcknowledgeAlertRecordsTheSignedInUser(t *testing.T) {
	user := uuid.New()
	repo := &recordingAlerts{firing: uuid.New()}
	h := NewAlertHandler(repo, testAuditor(t))
	r := gin.New()
	r.POST("/rules/:id/ack", signedInAs(user), h.AcknowledgeRule)

	w := credentialsRequest(t, r, "POST", "/rules/"+repo.firing.String()+"/ack", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("ack: %d %s", w.Code, w.Body)
	}
	if repo.event == nil || repo.event.AckedBy == nil || *repo.event.AckedBy != user {
		t.Fatalf("acked_by = %+v, want %s", repo.event, user)
	}
}
