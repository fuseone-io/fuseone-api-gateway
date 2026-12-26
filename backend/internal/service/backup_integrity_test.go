// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// Use a real Git round trip. Direct calls to collect and apply on a fresh
// directory miss both tracked files of earlier commits and untracked empty directories.
func localBackupRepo(t *testing.T, legacy bool) BackupConfig {
	t.Helper()
	dir := t.TempDir()
	r, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := r.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("test"), 0644); err != nil {
		t.Fatal(err)
	}
	if legacy {
		if err := os.Mkdir(filepath.Join(dir, "apisix"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"version":"1.0"}`), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "apisix", "routes.json"), []byte(`{"list":[{"key":"/apisix/routes/old","value":{"id":"old","uri":"/old"}}],"total":1}`), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := wt.Add("."); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Commit("seed", &git.CommitOptions{Author: &object.Signature{Name: "Test", Email: "test@example.org", When: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	head, err := r.Head()
	if err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(t.TempDir(), "local.git")
	if _, err := git.PlainClone(remote, true, &git.CloneOptions{URL: dir}); err != nil {
		t.Fatal(err)
	}
	return BackupConfig{RepoURL: remote, Branch: head.Name().Short()}
}

func TestLatestBackupExcludesTheLastRemovedRoute(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	cfg := localBackupRepo(t, false)
	storePut(t, s.store, s.gw, "routes", "r1", `{"id":"r1","uri":"/retired"}`)
	if _, err := s.svc.CreateBackup(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.Delete(ctx, s.gw, "routes", "r1"); err != nil {
		t.Fatal(err)
	}
	latest, err := s.svc.CreateBackup(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.svc.Restore(ctx, cfg, latest.SHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.store.Get(ctx, s.gw, "routes", "r1"); err != nil || ok {
		t.Fatalf("restoring the second commit recreated the removed route: found=%v result=%+v err=%v", ok, result, err)
	}
}

func TestEmptyV2NeverRestoresAnOlderVersion1(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	cfg := localBackupRepo(t, true)
	s.admin.routes = nil
	latest, err := s.svc.CreateBackup(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.svc.Restore(ctx, cfg, latest.SHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.store.Get(ctx, s.gw, "routes", "old"); err != nil || ok || result.Applied != 0 {
		t.Fatalf("restoring empty v2 applied the old v1 route to the default environment: found=%v result=%+v err=%v", ok, result, err)
	}
}

func TestIncompleteAdminReadDoesNotPublishABackup(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	cfg := localBackupRepo(t, false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/apisix/admin/routes" {
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(APISIXListResponse{List: []APISIXNode{}})
	}))
	defer srv.Close()
	s.svc.clients = adminClients{s.apisixEnv: NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())}
	if commit, err := s.svc.CreateBackup(ctx, cfg); err == nil {
		t.Fatalf("published backup %s after HTTP 503 listing routes", commit.SHA)
	}
}

// Publish a complete switch of route and upstream after routes have been read.
type changingBackupStore struct {
	*repository.GatewayConfigRepository
	switched bool
}

func (s *changingBackupStore) Entries(ctx context.Context, env uuid.UUID, kind string) ([]repository.Entry, error) {
	entries, err := s.GatewayConfigRepository.Entries(ctx, env, kind)
	if err != nil || kind != "routes" || s.switched {
		return entries, err
	}
	s.switched = true
	_, err = s.Batch(ctx, env, func(repository.BatchReader) ([]repository.Write, error) {
		return []repository.Write{
			{Kind: "upstreams", ID: "blue", Delete: true},
			{Kind: "upstreams", ID: "green", Value: json.RawMessage(`{"id":"green","nodes":{"localhost:82":1}}`)},
			{Kind: "routes", ID: "r1", Value: json.RawMessage(`{"id":"r1","uri":"/a","upstream_id":"green"}`)},
		}, nil
	})
	return entries, err
}

func TestBackupReadsOneGatewayRevision(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	storePut(t, s.store, s.gw, "upstreams", "blue", `{"id":"blue","nodes":{"localhost:81":1}}`)
	storePut(t, s.store, s.gw, "routes", "r1", `{"id":"r1","uri":"/a","upstream_id":"blue"}`)
	s.svc.store = &changingBackupStore{GatewayConfigRepository: s.store}
	dir := t.TempDir()
	if err := s.svc.collect(ctx, dir); err != nil {
		t.Fatal(err)
	}
	var routes map[string]struct {
		Upstream string `json:"upstream_id"`
	}
	var upstreams map[string]json.RawMessage
	readJSON(t, filepath.Join(dir, "environments", "bk-gw", "routes.json"), &routes)
	readJSON(t, filepath.Join(dir, "environments", "bk-gw", "upstreams.json"), &upstreams)
	if _, ok := upstreams[routes["r1"].Upstream]; !ok {
		t.Fatalf("inconsistent backup: route points to %q but upstreams are %v", routes["r1"].Upstream, upstreams)
	}
}

func TestLegacyRestorePreservesMatchingCertificateKey(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	sealer := sealing.New("test-backup-key")
	key, err := sealer.Seal("example")
	if err != nil {
		t.Fatal(err)
	}
	current, _ := json.Marshal(map[string]string{"id": "s1", "cert": "CERT", "key": key})
	storePut(t, s.store, s.gw, "ssls", "s1", string(current))
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "apisix"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"version":"1.0"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "apisix", "ssls.json"), []byte(`{"list":[{"key":"/apisix/ssls/s1","value":{"id":"s1","cert":"CERT","snis":["test.example.org"]}}],"total":1}`), 0644); err != nil {
		t.Fatal(err)
	}
	result, err := s.svc.apply(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.store.Get(ctx, s.gw, "ssls", "s1")
	if err != nil || !ok {
		t.Fatalf("reading certificate: found=%v err=%v", ok, err)
	}
	var ssl struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(got, &ssl); err != nil {
		t.Fatal(err)
	}
	if ssl.Key != key {
		t.Fatalf("private key for matching certificate lost, result=%+v", result)
	}
}

func TestRestoreRequiresReadableSealedCredentials(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	write := func(sealer *sealing.Sealer) {
		raw, err := sealer.SealSecretCredentials("vault/example", json.RawMessage(`{"id":"vault/example","uri":"http://vault","token":"dummy"}`))
		if err != nil {
			t.Fatal(err)
		}
		storePut(t, s.store, s.gw, "secrets", "vault/example", string(raw))
	}
	s.admin.routes = nil
	write(sealing.New("test-source-key"))
	dir := t.TempDir()
	if err := s.svc.collect(ctx, dir); err != nil {
		t.Fatal(err)
	}
	local := sealing.New("test-destination-key")
	write(local)
	registry := NewAPISIXClientRegistry(repository.NewEnvironmentRepository(s.pool), &config.APISIXConfig{}, zap.NewNop())
	registry.SetRecorder(s.store)
	registry.SetSealer(local)
	s.svc.clients = registry
	before, err := s.store.Revision(ctx, s.gw)
	if err != nil {
		t.Fatal(err)
	}
	result, applyErr := s.svc.apply(ctx, dir)
	snap, err := s.store.Snapshot(ctx, s.gw)
	if err != nil {
		t.Fatal(err)
	}
	_, problems := local.OpenSnapshot(snap.JSON)
	if len(problems) > 0 || snap.Revision != before || (applyErr == nil && (result == nil || len(result.Skipped) == 0)) {
		t.Fatalf("revision %d -> %d, snapshot errors=%d, restore result=%+v, error=%v", before, snap.Revision, len(problems), result, applyErr)
	}
}

func TestBackupRejectsOrRoundTripsMultiComponentSlugs(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	if _, err := s.pool.Exec(ctx, `UPDATE environments SET slug='team/qa' WHERE id=$1`, s.gw); err != nil {
		t.Fatal(err)
	}
	storePut(t, s.store, s.gw, "routes", "r1", `{"id":"r1","uri":"/team"}`)
	dir := t.TempDir()
	if err := s.svc.collect(ctx, dir); err != nil {
		return
	}
	if _, err := s.store.Delete(ctx, s.gw, "routes", "r1"); err != nil {
		t.Fatal(err)
	}
	result, err := s.svc.apply(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.store.Get(ctx, s.gw, "routes", "r1"); err != nil || !ok {
		t.Fatalf("route not restored on original instance: result=%+v err=%v", result, err)
	}
}

func TestBackupIncludesAdminSecretManagerIDs(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	admin := &fakeAdmin{objs: map[string]map[string]any{
		"secrets/vault/team": {"id": "vault/team", "uri": "http://vault", "token": "dummy-vault-token"},
	}}
	srv := httptest.NewServer(admin)
	defer srv.Close()
	client := NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
	client.SetSealer(sealing.New("test-config-key"))
	s.svc.clients = adminClients{s.apisixEnv: client}
	dir := t.TempDir()
	if err := s.svc.collect(ctx, dir); err != nil {
		t.Fatal(err)
	}
	var managers map[string]json.RawMessage
	readJSON(t, filepath.Join(dir, "environments", "bk-apisix", "secrets.json"), &managers)
	raw, ok := managers["vault/team"]
	if !ok || bytes.Contains(raw, []byte("dummy-vault-token")) {
		t.Fatal("expected the full manager id and no plaintext credential")
	}
}

func TestRestoreGroupBeforeItsConsumer(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	var group, consumer atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apisix/admin/consumers/ann":
			if !group.Load() {
				http.Error(w, "group not found", http.StatusBadRequest)
				return
			}
			consumer.Store(true)
		case "/apisix/admin/consumer_groups/team":
			group.Store(true)
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	s.svc.clients = adminClients{s.apisixEnv: NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())}
	env, err := repository.NewEnvironmentRepository(s.pool).GetByID(ctx, s.apisixEnv)
	if err != nil || env == nil {
		t.Fatalf("environment: %v", err)
	}
	result := new(RestoreResult)
	s.svc.restoreInto(ctx, *env, map[string]map[string]json.RawMessage{
		"consumers":       {"ann": json.RawMessage(`{"username":"ann","group_id":"team"}`)},
		"consumer_groups": {"team": json.RawMessage(`{"id":"team","plugins":{}}`)},
	}, result)
	if !consumer.Load() || !group.Load() || result.Applied != 2 || len(result.Skipped) != 0 {
		t.Fatalf("expected both restored, got %+v", result)
	}
}

func TestLegacyRestoreDoesNotDuplicateAConvertedGlobalRule(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	rule := json.RawMessage(`{"id":"cors","plugins":{"cors":{}}}`)
	flow, err := FlowFromGlobalRule("cors", rule)
	if err != nil {
		t.Fatal(err)
	}
	storePut(t, s.store, s.gw, "platform_flows", GlobalRuleFlowID("cors"), string(flow))
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "apisix"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"version":"1.0"}`), 0644); err != nil {
		t.Fatal(err)
	}
	legacy := APISIXListResponse{List: []APISIXNode{{Key: "/apisix/global_rules/cors", Value: rule}}, Total: 1}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "apisix", "global_rules.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
	result, err := s.svc.apply(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	_, hasRule, err := s.store.Get(ctx, s.gw, "global_rules", "cors")
	if err != nil {
		t.Fatal(err)
	}
	_, hasFlow, err := s.store.Get(ctx, s.gw, "platform_flows", GlobalRuleFlowID("cors"))
	if err != nil {
		t.Fatal(err)
	}
	if hasRule && hasFlow {
		t.Fatalf("both the legacy rule and its converted platform flow are present: %+v", result)
	}
}
