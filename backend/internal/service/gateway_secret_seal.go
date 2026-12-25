// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// SealStoredSecretCredentials seals the credentials that secret managers
// recorded before they were sealed still hold in clear, in each environment
// of envs. It returns how many managers it rewrote; managers without a
// credential in clear are not written.
func SealStoredSecretCredentials(ctx context.Context, store AdminStore, envs []uuid.UUID, sealer *sealing.Sealer) (int, error) {
	sealed := 0
	for _, env := range envs {
		entries, err := store.Entries(ctx, env, "secrets")
		if err != nil {
			return sealed, fmt.Errorf("environment %s: %w", env, err)
		}
		for _, e := range entries {
			if !sealing.HasPlainSecretCredentials(e.ID, e.Value) {
				continue
			}
			id := e.ID
			// read again under the revision lock: an edit made meanwhile wins
			prepare := func(r repository.Reader) (json.RawMessage, error) {
				current, found, err := r.Get("secrets", id)
				if err != nil || !found {
					return nil, fmt.Errorf("secret manager %s: gone (%v)", id, err)
				}
				return sealer.SealSecretCredentials(id, current)
			}
			if _, err := store.Write(ctx, env, repository.Write{Kind: "secrets", ID: id, Prepare: prepare}); err != nil {
				return sealed, fmt.Errorf("environment %s: %w", env, err)
			}
			sealed++
		}
	}
	return sealed, nil
}
