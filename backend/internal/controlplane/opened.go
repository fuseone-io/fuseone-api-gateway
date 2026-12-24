// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// Opened reads snapshots from src with their sealed certificate keys opened
// (see package sealing), as the data planes need them. A key that cannot be
// opened, or any sealed key when sealer is nil, is dropped and reported to
// warn: the data plane then skips that certificate.
func Opened(src Snapshots, sealer *sealing.Sealer, warn func(string)) Snapshots {
	if sealer == nil {
		// No key: nothing opens; OpenSnapshot drops every sealed key.
		sealer = sealing.New("\x00no GATEWAY_CONFIG_KEY")
	}
	return opened{src, sealer, warn}
}

type opened struct {
	src    Snapshots
	sealer *sealing.Sealer
	warn   func(string)
}

func (o opened) SnapshotSince(ctx context.Context, env uuid.UUID, known int64) (repository.ConfigSnapshot, bool, error) {
	snap, changed, err := o.src.SnapshotSince(ctx, env, known)
	if err != nil || !changed {
		return snap, changed, err
	}
	var problems []string
	snap.JSON, problems = o.sealer.OpenSnapshot(snap.JSON)
	for _, p := range problems {
		o.warn("environment " + env.String() + ": " + p)
	}
	return snap, true, nil
}
