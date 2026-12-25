// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

// DataPlaneOnlineWithin is how recent a data plane's last contact is when
// it is online: a live stream is recorded every minute (the console's Data
// Planes page uses the same window).
const DataPlaneOnlineWithin = 3 * time.Minute

// DataPlaneLister lists an environment's data planes
// (repository.DataPlaneRepository).
type DataPlaneLister interface {
	List(ctx context.Context, env uuid.UUID) ([]repository.DataPlane, error)
}

// GatewayStatus is how the environment's gateway is: healthy, degraded or
// unhealthy. On APISIX, whether its Admin API answers. On the FuseOne
// Gateway, by its data planes (those not revoked, with a valid
// certificate): none online is unhealthy; some offline, or one refusing a
// revision, degraded.
func (c *APISIXClient) GatewayStatus(ctx context.Context) string {
	if a := c.admin(ctx); a != nil {
		return a.gatewayStatus(ctx)
	}
	if err := c.HealthCheck(ctx); err != nil {
		return "unhealthy"
	}
	return "healthy"
}

func (a *storeAdmin) gatewayStatus(ctx context.Context) string {
	if a.planes == nil {
		return "unhealthy"
	}
	planes, err := a.planes.List(ctx, a.env)
	if err != nil {
		return "unhealthy"
	}
	now := a.now()
	total, online, refusing := 0, 0, false
	for _, dp := range planes {
		if dp.RevokedAt != nil || !dp.CertExpiresAt.After(now) {
			continue
		}
		total++
		if dp.LastSeenAt != nil && now.Sub(*dp.LastSeenAt) <= DataPlaneOnlineWithin {
			online++
			refusing = refusing || dp.RefusedRevision > 0
		}
	}
	switch {
	case online == 0:
		return "unhealthy"
	case online < total || refusing:
		return "degraded"
	default:
		return "healthy"
	}
}
