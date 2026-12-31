// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

type AuditLogger struct {
	repo   *repository.AuditRepository
	logger *zap.Logger
}

func NewAuditLogger(repo *repository.AuditRepository, logger *zap.Logger) *AuditLogger {
	return &AuditLogger{repo: repo, logger: logger}
}

func (a *AuditLogger) Log(c *gin.Context, action, resourceType string, resourceID *string, details string, status string, errorMessage string) {
	userID, _ := GetUserID(c)
	userName := GetUserName(c)

	log := &model.AuditLog{
		UserID:       userID,
		UserName:     userName,
		ActorKind:    GetActorKind(c),
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Details:      auditDetails(details),
		IPAddress:    c.ClientIP(),
		UserAgent:    c.GetHeader("User-Agent"),
		Status:       status,
		ErrorMessage: errorMessage,
	}
	if token, ok := GetAPITokenID(c); ok {
		log.APITokenID = &token
		log.APITokenName = GetAPITokenName(c)
	}

	ctx := context.WithoutCancel(c.Request.Context())
	go func() {
		if err := a.repo.Create(ctx, log); err != nil {
			a.logger.Error("failed to create audit log",
				zap.Error(err),
				zap.String("action", action),
				zap.String("resource_type", resourceType),
			)
		}
	}()
}

func (a *AuditLogger) LogSuccess(c *gin.Context, action, resourceType string, resourceID *string, details string) {
	a.Log(c, action, resourceType, resourceID, details, "success", "")
}

func (a *AuditLogger) LogError(c *gin.Context, action, resourceType string, resourceID *string, details string, errMsg string) {
	a.Log(c, action, resourceType, resourceID, details, "error", errMsg)
}

// auditDetails makes details valid JSON for the details column (JSONB):
// empty becomes {}, text that is not JSON becomes a JSON string. Otherwise
// the insert fails and, being asynchronous, the entry is lost.
func auditDetails(details string) string {
	if strings.TrimSpace(details) == "" {
		return "{}"
	}
	if !json.Valid([]byte(details)) {
		b, _ := json.Marshal(details)
		details = string(b)
	}
	return withoutNUL(details)
}

// withoutNUL replaces the escape \u0000 in JSON text with \ufffd: Postgres
// refuses NUL in JSONB. An escaped backslash followed by "u0000" is text and
// stays.
func withoutNUL(text string) string {
	if !strings.Contains(text, `\u0000`) {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '\\' || i+1 >= len(text) {
			b.WriteByte(text[i])
			continue
		}
		if strings.HasPrefix(text[i:], `\u0000`) {
			b.WriteString(`\ufffd`)
			i += len(`\u0000`) - 1
			continue
		}
		b.WriteString(text[i : i+2]) // an escape: \\, \", \n...
		i++
	}
	return b.String()
}
