// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"net/http"
)

// The consumer labels of a portal subscription's consumer: the service it
// is bound to (fuseone-gw serves it there alone) and the subscription that
// manages it.
const (
	portalServiceLabel      = "_fuseone_service"
	portalSubscriptionLabel = "_fuseone_subscription"
)

type portalWritesKey struct{}

// portalWrites marks ctx as the portal credentials' own: only their writes
// change or remove a consumer a portal subscription manages.
func portalWrites(ctx context.Context) context.Context {
	return context.WithValue(ctx, portalWritesKey{}, true)
}

func writesPortal(ctx context.Context) bool {
	v, _ := ctx.Value(portalWritesKey{}).(bool)
	return v
}

// portalManaged tells a consumer a portal subscription manages.
func portalManaged(consumer map[string]any) bool {
	labels, _ := consumer["labels"].(map[string]any)
	_, ok := labels[portalSubscriptionLabel]
	return ok
}

// guardPortalConsumer refuses, outside the portal credentials, a write that
// would change or remove a consumer a portal subscription manages (its key
// unbound, or kept after a revocation), or mark one as such. previous is
// nil when there is none; next is nil for a deletion.
func guardPortalConsumer(ctx context.Context, id string, previous json.RawMessage, next map[string]any) error {
	if writesPortal(ctx) {
		return nil
	}
	if previous != nil {
		var prev map[string]any
		if json.Unmarshal(previous, &prev) == nil && portalManaged(prev) {
			return refuse(http.StatusConflict,
				"consumer %s is managed by a developer portal subscription: suspend or revoke the subscription instead", id)
		}
	}
	if next != nil && portalManaged(next) {
		return refuse(http.StatusBadRequest, "the consumer label %s is reserved for the developer portal", portalSubscriptionLabel)
	}
	return nil
}
