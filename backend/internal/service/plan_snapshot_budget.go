// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"net/http"

	"github.com/fuseone/api-gateway/internal/repository"
)

// IsPlanSnapshotTooLarge tells a write refused because it would take an
// environment's plans snapshot past its budget: by the plans repository,
// the database, or the gateway store (GatewayError).
func IsPlanSnapshotTooLarge(err error) bool {
	var gw *GatewayError
	return repository.IsPlanSnapshotTooLarge(err) ||
		errors.As(err, &gw) && gw.Status == http.StatusConflict && gw.Code == repository.PlanSnapshotTooLargeCode
}
