// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// An installation without GATEWAY_CONFIG_KEY, or one where the migration
// hasn't completed, can still have plaintext credentials in the store.
func TestBackupGWProtectsExistingPlainCredentials(t *testing.T) {
	for _, mode := range []string{"no_key", "migration_pending"} {
		t.Run(mode, func(t *testing.T) {
			s := newBackupSetup(t)
			ctx := context.Background()
			cfg := localBackupRepo(t, false)
			unsealed := NewStoreAdminClient(s.store, s.gw, nil, zap.NewNop())
			if _, err := unsealed.CreateWithID(ctx, "secrets/vault", "sample", json.RawMessage(`{"uri":"http://vault","token":"test-marker-only"}`)); err != nil {
				t.Fatal(err)
			}
			var sealer *sealing.Sealer
			if mode == "migration_pending" {
				sealer = sealing.New("test-key")
			}
			s.svc.clients.(adminClients)[s.gw] = NewStoreAdminClient(s.store, s.gw, sealer, zap.NewNop())
			_, err := s.svc.CreateBackup(ctx, cfg)
			if err != nil {
				if sealer != nil || !strings.Contains(err.Error(), "GATEWAY_CONFIG_KEY") {
					t.Fatal(err)
				}
				return
			}
			repo, err := git.PlainOpen(cfg.RepoURL)
			if err != nil {
				t.Fatal(err)
			}
			head, err := repo.Head()
			if err != nil {
				t.Fatal(err)
			}
			commit, err := repo.CommitObject(head.Hash())
			if err != nil {
				t.Fatal(err)
			}
			file, err := commit.File("environments/bk-gw/secrets.json")
			if err != nil {
				t.Fatal(err)
			}
			raw, err := file.Contents()
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(raw, "test-marker-only") {
				t.Fatal("a plaintext test token reached the Git commit")
			}
			if sealer == nil {
				t.Fatal("a backup was published without a key")
			}
			var values map[string]struct {
				Token string `json:"token"`
			}
			if err := json.Unmarshal([]byte(raw), &values); err != nil {
				t.Fatal(err)
			}
			if plain, err := sealer.Open(values["vault/sample"].Token); err != nil || plain != "test-marker-only" {
				t.Fatal("backup lost the credential")
			}
		})
	}
}

// Both directory targets are empty and local to the test.
func TestBackupRefusesSymlinkedLayoutDirectories(t *testing.T) {
	for _, layout := range []string{"apisix", "environments"} {
		t.Run(layout, func(t *testing.T) {
			s := newBackupSetup(t)
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "empty"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("empty", filepath.Join(dir, layout)); err != nil {
				t.Skip(err)
			}
			if layout == "environments" {
				if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"version":"2","environments":[{"slug":"bk-gw","engine":"fuseone-gw"}]}`), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.svc.apply(context.Background(), dir); err == nil {
				t.Fatal("accepted a symbolic link for the layout directory")
			}
		})
	}
}

func TestBackupLegacyRuleRestore(t *testing.T) {
	for _, mode := range []string{"unconverted_destination", "incoming_flow_collision", "incoming_list"} {
		t.Run(mode, func(t *testing.T) {
			s := newBackupSetup(t)
			ctx := context.Background()
			env, err := repository.NewEnvironmentRepository(s.pool).GetByID(ctx, s.gw)
			if err != nil || env == nil {
				t.Fatal("missing environment")
			}
			rule := json.RawMessage(`{"id":"guard","plugins":{"cors":{}}}`)
			flow := GlobalRuleFlowID("guard")
			contents := map[string]map[string]json.RawMessage{"global_rules": {"guard": rule}}
			switch mode {
			case "unconverted_destination":
				storePut(t, s.store, s.gw, "global_rules", "guard", string(rule))
			case "incoming_flow_collision":
				contents["platform_flows"] = map[string]json.RawMessage{flow: json.RawMessage(`{"id":"global-guard","stage":"pre","plugins":{"request-id":{}}}`)}
			case "incoming_list":
				contents["lists"] = map[string]json.RawMessage{"offices": json.RawMessage(`{"id":"offices","kind":"ip","items":[{"value":"192.0.2.1"}]}`)}
				contents["global_rules"]["guard"] = json.RawMessage(`{"id":"guard","plugins":{"ip-restriction":{"whitelist":["$list://offices"]}}}`)
			}
			before, err := s.store.Revision(ctx, s.gw)
			if err != nil {
				t.Fatal(err)
			}
			result := new(RestoreResult)
			s.svc.restoreInto(ctx, *env, contents, result)
			after, err := s.store.Revision(ctx, s.gw)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "incoming_flow_collision" {
				if result.Applied != 0 || len(result.Skipped) == 0 || before != after {
					t.Fatalf("overlapping flow writes accepted: %+v, revisions %d->%d", result, before, after)
				}
				return
			}
			_, hasRule, err := s.store.Get(ctx, s.gw, "global_rules", "guard")
			if err != nil {
				t.Fatal(err)
			}
			_, hasFlow, err := s.store.Get(ctx, s.gw, "platform_flows", flow)
			if err != nil {
				t.Fatal(err)
			}
			if hasRule || !hasFlow || len(result.Skipped) != 0 || after != before+1 || result.Applied != len(contents) {
				t.Fatalf("rule=%v flow=%v result=%+v revisions %d->%d", hasRule, hasFlow, result, before, after)
			}
		})
	}
}
