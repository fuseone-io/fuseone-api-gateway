// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
)

// The console reads an environment's own metrics; the default one also
// shows the rows no environment claims (sources not listed in any metrics
// URL, and what was recorded before metrics had an environment).
func TestMetricsScopeOfAnEnvironment(t *testing.T) {
	prod := model.Environment{ID: uuid.New(), Slug: "prod", IsDefault: true}
	stage := model.Environment{ID: uuid.New(), Slug: "stage"}
	scope := MetricsScope(policyEnvs{prod, stage})
	ctx := context.Background()
	for _, c := range []struct {
		name string
		id   uuid.UUID
		want []uuid.UUID
	}{
		{"default", prod.ID, []uuid.UUID{prod.ID, uuid.Nil}},
		{"no header: the default", uuid.Nil, []uuid.UUID{prod.ID, uuid.Nil}},
		{"another", stage.ID, []uuid.UUID{stage.ID}},
		{"unknown: nothing else", uuid.MustParse("00000000-0000-0000-0000-000000000042"),
			[]uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000042")}},
	} {
		got, err := scope(ctx, c.id)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
