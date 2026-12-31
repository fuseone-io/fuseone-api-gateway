// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// The plans variant has its certificate keys opened like any snapshot, its
// plan kinds and lease state kept as read; the lease state passes through.
func TestOpenedPlansVariantsCarryPlainKeys(t *testing.T) {
	s := sealing.New("k")
	sealed, _ := s.Seal("PRIVATE")
	fp := &fakePlans{}
	v := variantAt(7, 3)
	v.JSON = json.RawMessage(`{"routes":[],"plan_access":[{"id":"s1"}],"ssls":[{"id":"a","cert":"C","key":"` + sealed + `"}]}`)
	fp.set(v)
	var warned []string
	src := OpenedPlans(fp, s, func(m string) { warned = append(warned, m) })
	got, err := src.PlanVariant(context.Background(), uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got.JSON), `"key":"PRIVATE"`) || !strings.Contains(string(got.JSON), `"plan_access":[{"id":"s1"}]`) ||
		got.Revision != 7 || got.State != v.State || !got.Complete || len(warned) != 0 {
		t.Fatalf("variant %+v %s %v", got, got.JSON, warned)
	}
	if st, err := src.LeaseState(context.Background(), uuid.New()); err != nil || st != v.State {
		t.Fatalf("lease state %+v %v", st, err)
	}
	var _ repository.PlanVariant = got
}
