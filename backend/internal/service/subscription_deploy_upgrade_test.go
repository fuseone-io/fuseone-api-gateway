// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"testing"

	"github.com/fuseone/api-gateway/migrations"
)

// An active subscription predates the first deployment on schema 50.
// Reapplying the same deployment after the upgrade must not leave the
// old default grant in place indefinitely.
func TestReviewDeployBeforeMigration51(t *testing.T) {
	s := newSubSetup(t)
	ctx := context.Background()
	migrate := func(direction string) {
		t.Helper()
		sql, err := migrations.FS.ReadFile("000051_deployment_marks_plans." + direction + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.pool.Exec(ctx, string(sql)); err != nil {
			t.Fatal(err)
		}
	}
	migrate("down")
	api := s.api(t)
	s.approve(t, api, "gold")
	s.deploy(t, api, s.staging)
	migrate("up")
	s.deploy(t, api, s.staging)
	if err := s.svc.ProvisionAPI(ctx, api); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if old, current := s.defAdmin.group("alice"), s.stg.group("alice"); old != nil || current != "gold" {
		t.Fatalf("default=%v staging=%v after upgrade, redeploy and worker, want nil and gold", old, current)
	}
}
