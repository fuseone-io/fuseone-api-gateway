// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// backupAdmin is an APISIX Admin API serving routes, recording the PUTs.
type backupAdmin struct {
	mu     sync.Mutex
	routes map[string]string
	puts   map[string]string
}

func (f *backupAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kind, id, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/apisix/admin/"), "/")
	switch {
	case r.Method == http.MethodGet && id == "":
		list := []APISIXNode{}
		if kind == "routes" {
			for id, v := range f.routes {
				list = append(list, APISIXNode{Key: "/apisix/routes/" + id, Value: json.RawMessage(v)})
			}
		}
		_ = json.NewEncoder(w).Encode(APISIXListResponse{List: list, Total: len(list)})
	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		f.puts[kind+"/"+id] = string(body)
		_, _ = w.Write([]byte(`{"key":"/apisix/` + kind + `/` + id + `","value":` + string(body) + `}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// adminClients gives each environment's Admin API client.
type adminClients map[uuid.UUID]*APISIXClient

func (c adminClients) GetClient(_ context.Context, env uuid.UUID) (*APISIXClient, error) {
	return c[env], nil
}

type backupSetup struct {
	pool          *pgxpool.Pool
	store         *repository.GatewayConfigRepository
	gw, apisixEnv uuid.UUID
	admin         *backupAdmin
	svc           *BackupService
}

// newBackupSetup: a fuseone-gw environment (the default) and an APISIX one
// behind a fake Admin API.
func newBackupSetup(t *testing.T) *backupSetup {
	t.Helper()
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	if _, err := pool.Exec(ctx, `UPDATE environments SET is_default = false`); err != nil {
		t.Fatal(err)
	}
	gw := testdb.Env(t, pool, "bk-gw")
	apisixEnv := testdb.Env(t, pool, "bk-apisix")
	if _, err := pool.Exec(ctx, `UPDATE environments SET engine = 'fuseone-gw', is_default = true WHERE id = $1`, gw); err != nil {
		t.Fatal(err)
	}
	// the environments the migrations seed are not part of these tests
	if _, err := pool.Exec(ctx, `DELETE FROM environments WHERE id <> ALL($1)`, []uuid.UUID{gw, apisixEnv}); err != nil {
		t.Fatal(err)
	}
	admin := &backupAdmin{routes: map[string]string{"a1": `{"id":"a1","uri":"/apisix"}`}, puts: map[string]string{}}
	srv := httptest.NewServer(admin)
	t.Cleanup(srv.Close)
	store := repository.NewGatewayConfigRepository(pool)
	clients := adminClients{apisixEnv: NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())}
	svc := NewBackupService(repository.NewSettingsRepository(pool), nil, zap.NewNop())
	svc.SetEnvironments(repository.NewEnvironmentRepository(pool), store, clients)
	return &backupSetup{pool: pool, store: store, gw: gw, apisixEnv: apisixEnv, admin: admin, svc: svc}
}

func storePut(t *testing.T, store *repository.GatewayConfigRepository, env uuid.UUID, kind, id, value string) {
	t.Helper()
	if _, err := store.Put(context.Background(), env, kind, id, json.RawMessage(value)); err != nil {
		t.Fatal(err)
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func TestABackupCarriesEveryEnvironmentAndKind(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	storePut(t, s.store, s.gw, "routes", "r1", `{"id":"r1","uri":"/gw"}`)
	storePut(t, s.store, s.gw, "platform_flows", "f1", `{"id":"f1","plugins":{}}`)
	storePut(t, s.store, s.gw, "lists", "l1", `{"id":"l1","kind":"ip","items":[]}`)

	dir := t.TempDir()
	if err := s.svc.collect(ctx, dir); err != nil {
		t.Fatal(err)
	}
	var manifest BackupManifest
	readJSON(t, filepath.Join(dir, "manifest.json"), &manifest)
	if manifest.Version != backupVersion {
		t.Fatalf("version %q", manifest.Version)
	}
	engines := map[string]string{}
	for _, e := range manifest.Environments {
		engines[e.Slug] = e.Engine
	}
	if engines["bk-gw"] != EngineFuseoneGW || engines["bk-apisix"] != "apisix" {
		t.Fatalf("environments %v", manifest.Environments)
	}
	for kind, id := range map[string]string{"routes": "r1", "platform_flows": "f1", "lists": "l1"} {
		var got map[string]json.RawMessage
		readJSON(t, filepath.Join(dir, "environments", "bk-gw", kind+".json"), &got)
		if _, ok := got[id]; !ok {
			t.Errorf("bk-gw %s: %v", kind, got)
		}
	}
	var routes map[string]json.RawMessage
	readJSON(t, filepath.Join(dir, "environments", "bk-apisix", "routes.json"), &routes)
	if _, ok := routes["a1"]; !ok {
		t.Errorf("bk-apisix routes: %v", routes)
	}
}

func TestARestorePutsEachEnvironmentBack(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	storePut(t, s.store, s.gw, "routes", "r1", `{"id":"r1","uri":"/gw"}`)
	storePut(t, s.store, s.gw, "platform_flows", "f1", `{"id":"f1","plugins":{}}`)
	dir := t.TempDir()
	if err := s.svc.collect(ctx, dir); err != nil {
		t.Fatal(err)
	}
	// changed since the backup
	storePut(t, s.store, s.gw, "routes", "r1", `{"id":"r1","uri":"/changed"}`)
	if _, err := s.store.Delete(ctx, s.gw, "platform_flows", "f1"); err != nil {
		t.Fatal(err)
	}
	// an environment of the backup this instance does not have
	other := filepath.Join(dir, "environments", "gone")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "routes.json"), []byte(`{"x":{"id":"x"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var manifest BackupManifest
	readJSON(t, filepath.Join(dir, "manifest.json"), &manifest)
	manifest.Environments = append(manifest.Environments, BackupEnvironment{Slug: "gone", Engine: EngineFuseoneGW})
	data, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := s.store.Revision(ctx, s.gw)

	result, err := s.svc.apply(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.store.Get(ctx, s.gw, "routes", "r1"); !strings.Contains(string(v), "/gw") {
		t.Errorf("route r1: %s", v)
	}
	if _, ok, _ := s.store.Get(ctx, s.gw, "platform_flows", "f1"); !ok {
		t.Error("platform flow f1 not restored")
	}
	if after, _ := s.store.Revision(ctx, s.gw); after != before+1 {
		t.Errorf("revision %d → %d: a restore is one revision", before, after)
	}
	if got := s.admin.puts["routes/a1"]; !strings.Contains(got, "/apisix") {
		t.Errorf("APISIX route a1 put: %q", got)
	}
	if result.Applied != 3 {
		t.Errorf("applied %d, want 3", result.Applied)
	}
	if len(result.Skipped) != 1 || !strings.Contains(result.Skipped[0], "gone") {
		t.Errorf("skipped %v", result.Skipped)
	}
}

// A backup from before environments (apisix/<kind>.json) goes to the default
// environment.
func TestAVersion1BackupGoesToTheDefaultEnvironment(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "apisix"), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := APISIXListResponse{List: []APISIXNode{{Key: "/apisix/routes/old", Value: json.RawMessage(`{"id":"old","uri":"/old"}`)}}, Total: 1}
	data, _ := json.Marshal(legacy)
	if err := os.WriteFile(filepath.Join(dir, "apisix", "routes.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := s.svc.apply(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.store.Get(ctx, s.gw, "routes", "old"); !ok || result.Applied != 1 {
		t.Errorf("version 1 route not in the default environment (applied %d)", result.Applied)
	}
}
