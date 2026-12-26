// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"

	"github.com/google/uuid"
)

// MetricsScope returns the environments whose metrics the console shows
// for the environment id (uuid.Nil: the default one): its own, and for
// the default environment also the rows no environment claims (uuid.Nil:
// a source no metrics URL lists, or a row recorded before metrics had an
// environment).
func MetricsScope(envs SystemPolicyEnvironments) func(context.Context, uuid.UUID) ([]uuid.UUID, error) {
	return func(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
		list, err := envs.List(ctx)
		if err != nil {
			return nil, err
		}
		for _, env := range list {
			if (id == uuid.Nil && env.IsDefault) || (id != uuid.Nil && env.ID == id) {
				if env.IsDefault {
					return []uuid.UUID{env.ID, uuid.Nil}, nil
				}
				return []uuid.UUID{env.ID}, nil
			}
		}
		// an environment that is not there has no metrics of its own
		return []uuid.UUID{id}, nil
	}
}
