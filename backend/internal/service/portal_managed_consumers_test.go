// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// A consumer a portal subscription manages is written by the subscription
// alone: the Admin API refuses to change or delete it, which would unbind
// its key, and refuses the label that marks one.
func TestTheAdminAPILeavesPortalConsumersAlone(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	env := testdb.Env(t, pool, "managed")
	client := NewStoreAdminClient(repository.NewGatewayConfigRepository(pool), env, nil, zap.NewNop())
	managed := json.RawMessage(`{"username":"dev-1","labels":{"_fuseone_service":"svc","_fuseone_subscription":"1"},
		"plugins":{"key-auth":{"key":"k"}}}`)
	if _, err := client.Update(portalWrites(ctx), "consumers", "dev-1", managed); err != nil {
		t.Fatal(err)
	}
	status := func(err error) int {
		var ge *GatewayError
		if errors.As(err, &ge) {
			return ge.Status
		}
		return 0
	}
	_, err := client.Update(ctx, "consumers", "dev-1", json.RawMessage(`{"username":"dev-1","plugins":{"key-auth":{"key":"k"}}}`))
	if status(err) != http.StatusConflict {
		t.Fatalf("replacing it: %v", err)
	}
	_, err = client.Patch(ctx, "consumers", "dev-1", json.RawMessage(`{"labels":{"_fuseone_service":"other"}}`))
	if status(err) != http.StatusConflict {
		t.Fatalf("patching it: %v", err)
	}
	if err := client.Delete(ctx, "consumers", "dev-1"); status(err) != http.StatusConflict {
		t.Fatalf("deleting it: %v", err)
	}
	_, err = client.Update(ctx, "consumers", "forged", json.RawMessage(`{"username":"forged","labels":{"_fuseone_subscription":"2"}}`))
	if status(err) != http.StatusBadRequest {
		t.Fatalf("a consumer with the portal's label: %v", err)
	}
	// the operator's consumers, and binding one to a service, as before
	if _, err := client.Update(ctx, "consumers", "ops", json.RawMessage(`{"username":"ops","labels":{"_fuseone_service":"svc"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := client.Delete(ctx, "consumers", "ops"); err != nil {
		t.Fatal(err)
	}
	// the subscription itself still changes and removes it
	if err := client.Delete(portalWrites(ctx), "consumers", "dev-1"); err != nil {
		t.Fatal(err)
	}
}

// A restore leaves a portal subscription's consumer to the subscription:
// the backup's copy (an older key, a revoked subscription's) is not
// written back, and the subscriptions' consumers are reconciled after.
func TestARestoreLeavesPortalConsumersToTheirSubscriptions(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	storePut(t, s.store, s.gw, "consumers", "dev-1",
		`{"username":"dev-1","labels":{"_fuseone_subscription":"1","_fuseone_service":"svc"},"plugins":{"key-auth":{"key":"old"}}}`)
	storePut(t, s.store, s.gw, "consumers", "ops", `{"username":"ops","plugins":{"key-auth":{"key":"ops"}}}`)
	dir := t.TempDir()
	if err := s.svc.collect(ctx, dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dev-1", "ops"} {
		if _, err := s.store.Delete(ctx, s.gw, "consumers", name); err != nil {
			t.Fatal(err)
		}
	}
	reconciled := 0
	s.svc.OnRestored(func(context.Context) { reconciled++ })
	result, err := s.svc.apply(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, _ := s.store.Get(ctx, s.gw, "consumers", "ops"); !found {
		t.Fatal("the operator's consumer was not restored")
	}
	if v, found, _ := s.store.Get(ctx, s.gw, "consumers", "dev-1"); found {
		t.Fatalf("the portal consumer was restored: %s", v)
	}
	if !slices.ContainsFunc(result.Skipped, func(m string) bool { return strings.Contains(m, "consumers/dev-1") }) {
		t.Fatalf("skipped: %v", result.Skipped)
	}
	if reconciled != 1 {
		t.Fatalf("portal credentials reconciled %d times after the restore, want 1", reconciled)
	}
}
