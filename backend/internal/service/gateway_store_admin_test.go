// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/pluginschemas"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// memStore is the configuration of an environment (or of the few given)
// in memory, as the Postgres repository keeps it: kind -> id -> value.
type memStore struct {
	mu    sync.Mutex
	env   uuid.UUID
	kinds map[string]map[string]json.RawMessage
	// others are the other environments' kinds
	others map[uuid.UUID]map[string]map[string]json.RawMessage
	writes int
}

func newMemStore(env uuid.UUID, others ...uuid.UUID) *memStore {
	m := &memStore{env: env, kinds: map[string]map[string]json.RawMessage{},
		others: map[uuid.UUID]map[string]map[string]json.RawMessage{}}
	for _, o := range others {
		m.others[o] = map[string]map[string]json.RawMessage{}
	}
	return m
}

func (m *memStore) bucket(env uuid.UUID, kind string) map[string]json.RawMessage {
	kinds := m.kinds
	if env != m.env {
		if kinds = m.others[env]; kinds == nil {
			panic("wrong environment")
		}
	}
	if kinds[kind] == nil {
		kinds[kind] = map[string]json.RawMessage{}
	}
	return kinds[kind]
}

func (m *memStore) list(env uuid.UUID, kind string) []json.RawMessage {
	b := m.bucket(env, kind)
	ids := make([]string, 0, len(b))
	for id := range b {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := []json.RawMessage{}
	for _, id := range ids {
		out = append(out, b[id])
	}
	return out
}

func (m *memStore) Entries(_ context.Context, env uuid.UUID, kind string) ([]repository.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.bucket(env, kind)
	out := []repository.Entry{}
	for _, id := range slices.Sorted(maps.Keys(b)) {
		out = append(out, repository.Entry{ID: id, Value: b[id]})
	}
	return out, nil
}

// memReader is a repository.Reader on the store, its lock held.
type memReader struct {
	m   *memStore
	env uuid.UUID
}

func (r memReader) Get(kind, id string) (json.RawMessage, bool, error) {
	v, ok := r.m.bucket(r.env, kind)[id]
	return v, ok, nil
}

func (r memReader) Referrer(kind, field, id string) (string, error) {
	b := r.m.bucket(r.env, kind)
	for _, key := range slices.Sorted(maps.Keys(b)) {
		var v map[string]any
		_ = json.Unmarshal(b[key], &v)
		if s, ok := v[field].(string); ok && s == id {
			return key, nil
		}
		if f, ok := v[field].(float64); ok && fmt.Sprintf("%.0f", f) == id {
			return key, nil
		}
	}
	return "", nil
}

func (m *memStore) Get(_ context.Context, env uuid.UUID, kind, id string) (json.RawMessage, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.bucket(env, kind)[id]
	return v, ok, nil
}

func (m *memStore) Write(_ context.Context, env uuid.UUID, w repository.Write) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if w.Prepare != nil {
		value, err := w.Prepare(memReader{m, env})
		if err != nil {
			return 0, err
		}
		w.Value = value
	}
	if w.Check != nil {
		if err := w.Check(func(kind string) ([]json.RawMessage, error) { return m.list(env, kind), nil }); err != nil {
			return 0, err
		}
	}
	b := m.bucket(env, w.Kind)
	switch {
	case w.Delete:
		delete(b, w.ID)
	case w.Create:
		if _, ok := b[w.ID]; ok {
			return 0, repository.ErrExists
		}
		b[w.ID] = w.Value
	default:
		b[w.ID] = w.Value
	}
	m.writes++
	return int64(m.writes), nil
}

func storeClient(t *testing.T, sealer *sealing.Sealer) (*APISIXClient, *memStore) {
	t.Helper()
	env := uuid.New()
	store := newMemStore(env)
	c := NewStoreAdminClient(store, env, sealer, zap.NewNop())
	c.store.now = func() time.Time { return time.Unix(1_767_225_600, 0) }
	return c, store
}

func obj(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return m
}

func gatewayErr(t *testing.T, err error) *GatewayError {
	t.Helper()
	var ge *GatewayError
	if !errors.As(err, &ge) {
		t.Fatalf("want a GatewayError, got %v", err)
	}
	return ge
}

func TestStoreAdminWritesAndReadsLikeTheAdminAPI(t *testing.T) {
	c, store := storeClient(t, nil)
	ctx := context.Background()

	// create without an id: one is given, with the times
	body, err := c.Create(ctx, "upstreams", json.RawMessage(`{"type":"roundrobin","nodes":{"10.0.0.1:80":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	created := obj(t, body)
	value := created["value"].(map[string]any)
	id := value["id"].(string)
	if !regexp.MustCompile(`^[0-9]{18}$`).MatchString(id) {
		t.Fatalf("generated id %q", id)
	}
	if created["key"] != "/apisix/upstreams/"+id {
		t.Fatalf("key %v", created["key"])
	}
	if value["create_time"] != float64(1_767_225_600) || value["update_time"] != float64(1_767_225_600) {
		t.Fatalf("times %v", value)
	}
	if _, ok := store.kinds["upstreams"][id]; !ok {
		t.Fatal("not in the store")
	}

	// put with an id, then update it: create_time is kept
	if _, err := c.CreateWithID(ctx, "routes", "r1", json.RawMessage(`{"uri":"/a","upstream_id":"`+id+`"}`)); err != nil {
		t.Fatal(err)
	}
	c.store.now = func() time.Time { return time.Unix(1_767_225_700, 0) }
	body, err = c.Update(ctx, "routes", "r1", json.RawMessage(`{"uri":"/b","upstream_id":"`+id+`","plugins":{"script":{"access":"x"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	r := obj(t, body)["value"].(map[string]any)
	if r["uri"] != "/b" || r["id"] != "r1" || r["create_time"] != float64(1_767_225_600) || r["update_time"] != float64(1_767_225_700) {
		t.Fatalf("updated %v", r)
	}
	if r["plugins"].(map[string]any)["script"] == nil {
		t.Fatal("a plugin only fuseone-gw has is kept")
	}

	// get and list
	body, err = c.Get(ctx, "routes", "r1")
	if err != nil || obj(t, body)["key"] != "/apisix/routes/r1" {
		t.Fatalf("get: %s %v", body, err)
	}
	list, err := c.List(ctx, "routes")
	if err != nil || list.Total != 1 || list.List[0].Key != "/apisix/routes/r1" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, err := c.Get(ctx, "routes", "nope"); gatewayErr(t, err).Status != 404 {
		t.Fatalf("missing: %v", err)
	}

	// patch merges objects, replaces arrays and removes nulls
	body, err = c.Patch(ctx, "routes", "r1", json.RawMessage(`{"methods":["GET"],"plugins":{"script":null,"cors":{}},"desc":"d"}`))
	if err != nil {
		t.Fatal(err)
	}
	r = obj(t, body)["value"].(map[string]any)
	plugins := r["plugins"].(map[string]any)
	if _, has := plugins["script"]; has || plugins["cors"] == nil || r["desc"] != "d" || r["uri"] != "/b" {
		t.Fatalf("patched %v", r)
	}
	if _, err := c.Patch(ctx, "routes", "nope", json.RawMessage(`{}`)); gatewayErr(t, err).Status != 404 {
		t.Fatalf("patch missing: %v", err)
	}

	// delete
	if err := c.Delete(ctx, "routes", "r1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.kinds["routes"]["r1"]; ok {
		t.Fatal("still stored")
	}
	if err := c.Delete(ctx, "routes", "r1"); err == nil {
		t.Fatal("deleting a missing route must fail")
	}
}

func TestStoreAdminRefusesWhatTheAdminAPIRefuses(t *testing.T) {
	c, _ := storeClient(t, nil)
	ctx := context.Background()
	status := func(err error) int { return gatewayErr(t, err).Status }

	if _, err := c.Create(ctx, "routes", json.RawMessage(`[1]`)); status(err) != 400 {
		t.Fatalf("not an object: %v", err)
	}
	if _, err := c.Create(ctx, "routes", json.RawMessage(`{`)); status(err) != 400 {
		t.Fatalf("not JSON: %v", err)
	}
	if _, err := c.Update(ctx, "routes", "a", json.RawMessage(`{"id":"b","uri":"/"}`)); status(err) != 400 {
		t.Fatalf("another id in the body: %v", err)
	}
	if _, err := c.Create(ctx, "nothing", json.RawMessage(`{}`)); status(err) != 404 {
		t.Fatalf("unknown resource: %v", err)
	}
	if _, err := c.Get(ctx, "routes/a/b", ""); err == nil {
		t.Fatal("nested paths are not resources")
	}
	// references must exist
	if _, err := c.CreateWithID(ctx, "routes", "r", json.RawMessage(`{"uri":"/","upstream_id":"u9"}`)); status(err) != 400 ||
		!strings.Contains(err.Error(), "upstream id [u9]") {
		t.Fatalf("missing upstream: %v", err)
	}
	for _, ref := range []string{`"service_id":"s9"`, `"plugin_config_id":"p9"`} {
		if _, err := c.CreateWithID(ctx, "routes", "r", json.RawMessage(`{"uri":"/",`+ref+`}`)); status(err) != 400 {
			t.Fatalf("%s: %v", ref, err)
		}
	}
	if _, err := c.CreateWithID(ctx, "consumers", "alice", json.RawMessage(`{"username":"alice","group_id":"g9"}`)); status(err) != 400 {
		t.Fatalf("missing group: %v", err)
	}
	// referenced resources cannot be deleted
	if _, err := c.CreateWithID(ctx, "upstreams", "u1", json.RawMessage(`{"nodes":{"a:1":1}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateWithID(ctx, "services", "s1", json.RawMessage(`{"upstream_id":"u1"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateWithID(ctx, "routes", "r1", json.RawMessage(`{"uri":"/","service_id":"s1"}`)); err != nil {
		t.Fatal(err)
	}
	err := c.Delete(ctx, "upstreams", "u1")
	if err == nil || !strings.Contains(err.Error(), "service [s1] is still using it") {
		t.Fatalf("upstream in use: %v", err)
	}
	if err := c.Delete(ctx, "services", "s1"); err == nil || !strings.Contains(err.Error(), "route [r1]") {
		t.Fatalf("service in use: %v", err)
	}
	if err := c.Delete(ctx, "routes", "r1"); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "services", "s1"); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "upstreams", "u1"); err != nil {
		t.Fatal(err)
	}
}

func TestStoreAdminConsumersSecretsAndPlugins(t *testing.T) {
	c, store := storeClient(t, nil)
	ctx := context.Background()

	// consumers are named by their username
	body, err := c.Create(ctx, "consumers", json.RawMessage(`{"username":"alice","plugins":{"key-auth":{"key":"k"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if obj(t, body)["key"] != "/apisix/consumers/alice" {
		t.Fatalf("consumer key: %s", body)
	}
	if _, err := c.Create(ctx, "consumers", json.RawMessage(`{}`)); gatewayErr(t, err).Status != 400 {
		t.Fatalf("no username: %v", err)
	}
	if _, err := c.Update(ctx, "consumers", "bob", json.RawMessage(`{"username":"carol"}`)); gatewayErr(t, err).Status != 400 {
		t.Fatalf("another username: %v", err)
	}

	// secret managers: secrets/<manager>/<id>, recorded as <manager>/<id>
	if _, err := c.CreateWithID(ctx, "secrets/vault", "1", json.RawMessage(`{"uri":"http://v","prefix":"kv","token":"t"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateWithID(ctx, "secrets/aws", "1", json.RawMessage(`{"region":"us-east-1"}`)); err != nil {
		t.Fatal(err)
	}
	stored := obj(t, store.kinds["secrets"]["vault/1"])
	if stored["id"] != "vault/1" {
		t.Fatalf("secret id %v", stored["id"])
	}
	list, err := c.List(ctx, "secrets/vault")
	if err != nil || list.Total != 1 || list.List[0].Key != "/apisix/secrets/vault/1" {
		t.Fatalf("vault secrets: %+v %v", list, err)
	}

	// the plugins this gateway builds; no schemas
	names, err := c.ListPlugins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := json.Unmarshal(names, &got); err != nil || !contains(got, "script") || !contains(got, "key-auth") {
		t.Fatalf("plugins %s %v", names, err)
	}
	if _, err := c.GetPluginSchema(ctx, "key-auth"); err != nil {
		t.Fatalf("key-auth schema: %v", err)
	}
	if err := c.HealthCheck(ctx); err != nil {
		t.Fatalf("health: %v", err)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestStoreAdminSealsCertificateKeysAndNeverReturnsThem(t *testing.T) {
	sealer := sealing.New("test-passphrase-for-the-store-admin")
	c, store := storeClient(t, sealer)
	ctx := context.Background()
	if _, err := c.CreateWithID(ctx, "ssls", "1", json.RawMessage(`{"cert":"CERT","key":"PRIVATE","snis":["a.test"]}`)); err != nil {
		t.Fatal(err)
	}
	stored := obj(t, store.kinds["ssls"]["1"])
	key, _ := stored["key"].(string)
	if !sealing.IsSealed(key) {
		t.Fatalf("key not sealed: %v", stored["key"])
	}
	if opened, err := sealer.Open(key); err != nil || opened != "PRIVATE" {
		t.Fatalf("opened %q %v", opened, err)
	}
	body, err := c.Get(ctx, "ssls", "1")
	if err != nil || strings.Contains(string(body), "PRIVATE") {
		t.Fatalf("read back %s %v", body, err)
	}
	if _, has := obj(t, body)["value"].(map[string]any)["key"]; has {
		t.Fatalf("the key is read back: %s", body)
	}
	// a patch without the key keeps it
	if _, err := c.Patch(ctx, "ssls", "1", json.RawMessage(`{"snis":["b.test"]}`)); err != nil {
		t.Fatal(err)
	}
	stored = obj(t, store.kinds["ssls"]["1"])
	if stored["key"] != key || stored["snis"].([]any)[0] != "b.test" {
		t.Fatalf("patched %v", stored)
	}

	// without a sealer, certificates are stored without their keys
	plain, plainStore := storeClient(t, nil)
	if _, err := plain.CreateWithID(ctx, "ssls", "1", json.RawMessage(`{"cert":"CERT","key":"PRIVATE"}`)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plainStore.kinds["ssls"]["1"]), "PRIVATE") {
		t.Fatal("an unsealed key was stored")
	}
}

// Every plugin fuseone-gw builds is listed (the list is kept by hand).
// The plugin list is the plugins the gateway has schemas for, and an
// environment on the gateway answers a plugin's schema from the artifact,
// with every data plane offline.
func TestPluginSchemasOnTheGatewayComeFromItsArtifact(t *testing.T) {
	names := pluginschemas.Names()
	if strings.Join(names, ",") != strings.Join(FuseoneGatewayPlugins, ",") {
		t.Errorf("schemas %v\nplugins %v", names, FuseoneGatewayPlugins)
	}
	client := NewStoreAdminClient(newMemStore(uuid.Nil), uuid.Nil, nil, zap.NewNop())
	ctx := context.Background()
	raw, err := client.GetPluginSchema(ctx, "cors")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := pluginschemas.Schema("cors")
	var got, exp any
	_ = json.Unmarshal(raw, &got)
	_ = json.Unmarshal(want, &exp)
	if !reflect.DeepEqual(got, exp) {
		t.Errorf("cors: %s", raw)
	}
	if _, err := client.GetPluginSchema(ctx, "no-such-plugin"); err == nil {
		t.Error("unknown plugin: no error")
	}
}

func TestFuseoneGatewayPluginsListEveryPluginTheGatewayBuilds(t *testing.T) {
	src, err := os.ReadFile("../../../gateway/src/plugins/mod.rs")
	if err != nil {
		t.Skipf("gateway source not found: %v", err)
	}
	start := strings.Index(string(src), "pub fn build(")
	if start < 0 {
		t.Fatal("build() not found")
	}
	body := string(src[start:])
	if end := strings.Index(body, "\n}\n"); end > 0 {
		body = body[:end]
	}
	arm := regexp.MustCompile(`(?m)^\s+((?:"[a-z0-9-]+"\s*\|\s*)*"[a-z0-9-]+")\s*=>`)
	name := regexp.MustCompile(`"([a-z0-9-]+)"`)
	for _, m := range arm.FindAllStringSubmatch(body, -1) {
		for _, n := range name.FindAllStringSubmatch(m[1], -1) {
			if strings.HasPrefix(n[1], "test-recorder") {
				continue
			}
			if !contains(FuseoneGatewayPlugins, n[1]) {
				t.Errorf("%s is built by fuseone-gw but not in FuseoneGatewayPlugins", n[1])
			}
		}
	}
}

func (m *memStore) Put(ctx context.Context, env uuid.UUID, kind, id string, value json.RawMessage) (int64, error) {
	return m.Write(ctx, env, repository.Write{Kind: kind, ID: id, Value: value})
}

func (m *memStore) Delete(ctx context.Context, env uuid.UUID, kind, id string) (int64, error) {
	return m.Write(ctx, env, repository.Write{Kind: kind, ID: id, Delete: true})
}

func TestRegistryServesEnvironmentsOnFuseoneGatewayFromTheStore(t *testing.T) {
	apisix := &fakeAdmin{objs: map[string]map[string]any{}}
	srv := httptest.NewServer(apisix)
	defer srv.Close()
	gw, old := uuid.New(), uuid.New()
	envs := fakeEnvs{envs: map[uuid.UUID]*model.Environment{
		gw:  {ID: gw, IsDefault: true, Engine: EngineFuseoneGW},
		old: {ID: old, AdminURL: srv.URL, Engine: EngineFuseoneGW},
	}}
	reg := NewAPISIXClientRegistry(envs, zap.NewNop())
	store := newMemStore(gw)
	reg.SetStore(store)
	ctx := context.Background()

	c, err := reg.GetClient(ctx, gw)
	if err != nil {
		t.Fatal(err)
	}
	route := json.RawMessage(`{"uri":"/","plugins":{"geoip-restriction":{"allow":[{"country":"BR"}]}}}`)
	if _, err := c.CreateWithID(ctx, "routes", "a", route); err != nil {
		t.Fatal(err)
	}
	// the fallback writes the default environment, on fuseone-gw too
	if _, err := reg.Fallback().CreateWithID(ctx, "global_rules", "g", json.RawMessage(`{"plugins":{}}`)); err != nil {
		t.Fatal(err)
	}
	// (a global rule, which is a platform flow there)
	if store.kinds["routes"]["a"] == nil || store.kinds["platform_flows"]["global-g"] == nil {
		t.Fatalf("store %v", store.kinds)
	}
	if len(apisix.objs) != 0 {
		t.Fatalf("APISIX was written: %v", apisix.objs)
	}
}

// interleaved: a store that runs another call right before a write
type interleaved struct {
	AdminStore
	before func()
}

func (s *interleaved) Write(ctx context.Context, env uuid.UUID, w repository.Write) (int64, error) {
	if f := s.before; f != nil {
		s.before = nil
		f()
	}
	return s.AdminStore.Write(ctx, env, w)
}

// stores: the in-memory store, and Postgres when TEST_DATABASE_URL is set.
func stores(t *testing.T) map[string]func(t *testing.T) (AdminStore, uuid.UUID) {
	return map[string]func(t *testing.T) (AdminStore, uuid.UUID){
		"memory": func(*testing.T) (AdminStore, uuid.UUID) {
			env := uuid.New()
			return newMemStore(env), env
		},
		"postgres": func(t *testing.T) (AdminStore, uuid.UUID) {
			pool, _ := testdb.Pool(t)
			return repository.NewGatewayConfigRepository(pool), testdb.Env(t, pool, "store")
		},
	}
}

func TestStoreAdminKeepsEditsMadeMeanwhileAndNeverReplacesOnCreate(t *testing.T) {
	for name, open := range stores(t) {
		t.Run(name, func(t *testing.T) {
			repo, env := open(t)
			s := &interleaved{AdminStore: repo}
			c := NewStoreAdminClient(s, env, nil, zap.NewNop())
			ctx := context.Background()
			if _, err := c.Update(ctx, "routes", "r1", raw(`{"uri":"/demo","name":"initial","desc":"initial"}`)); err != nil {
				t.Fatal(err)
			}
			// another edit lands between this one's request and its write
			s.before = func() {
				if _, err := c.Patch(ctx, "routes", "r1", raw(`{"desc":"edited description"}`)); err != nil {
					t.Error(err)
				}
			}
			if _, err := c.Patch(ctx, "routes", "r1", raw(`{"name":"edited name"}`)); err != nil {
				t.Fatal(err)
			}
			got := value(t, c, "routes", "r1")
			if got["name"] != "edited name" || got["desc"] != "edited description" {
				t.Errorf("an edit was lost: %v", got)
			}

			// a second create of the same id is refused, the first kept whole
			if _, err := c.Create(ctx, "routes", raw(`{"id":"r2","uri":"/original","name":"first"}`)); err != nil {
				t.Fatal(err)
			}
			_, err := c.Create(ctx, "routes", raw(`{"id":"r2","uri":"/another"}`))
			var ge *GatewayError
			if !errors.As(err, &ge) || ge.Status != 400 || !strings.Contains(ge.Message, "exists") {
				t.Fatalf("duplicate create: %v", err)
			}
			if got := value(t, c, "routes", "r2"); got["uri"] != "/original" || got["name"] != "first" {
				t.Errorf("original replaced: %v", got)
			}
		})
	}
}

func TestStoreAdminListsImportedConsumersAndKeepsTheirUsername(t *testing.T) {
	for name, open := range stores(t) {
		t.Run(name, func(t *testing.T) {
			repo, env := open(t)
			c := NewStoreAdminClient(repo, env, nil, zap.NewNop())
			ctx := context.Background()
			// as an import keeps it (TestImportCopiesEveryGatewayResourceOfAnEnvironment)
			if _, err := repo.Write(ctx, env, repository.Write{Kind: "consumers", ID: "ann",
				Value: raw(`{"username":"ann"}`)}); err != nil {
				t.Fatal(err)
			}
			list, err := c.List(ctx, "consumers")
			if err != nil || list.Total != 1 || list.List[0].Key != "/apisix/consumers/ann" {
				t.Fatalf("list %+v %v", list, err)
			}
			// a patch cannot rename the consumer away from its key
			_, err = c.Patch(ctx, "consumers", "ann", raw(`{"username":"bob"}`))
			var ge *GatewayError
			if !errors.As(err, &ge) || ge.Status != 400 {
				t.Fatalf("rename: %v", err)
			}
			if _, err := c.Patch(ctx, "consumers", "ann", raw(`{"desc":"d"}`)); err != nil {
				t.Fatal(err)
			}
			if got := value(t, c, "consumers", "ann"); got["username"] != "ann" || got["desc"] != "d" {
				t.Errorf("patched: %v", got)
			}
		})
	}
}

func TestStoreAdminReferencesAreLookedUpNotScanned(t *testing.T) {
	for name, open := range stores(t) {
		t.Run(name, func(t *testing.T) {
			repo, env := open(t)
			c := NewStoreAdminClient(repo, env, nil, zap.NewNop())
			ctx := context.Background()
			for _, id := range []string{"u1", "u2"} {
				if _, err := c.Update(ctx, "upstreams", id, raw(`{"type":"roundrobin","nodes":{"127.0.0.1:1":1}}`)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.Update(ctx, "routes", "r1", raw(`{"uri":"/a","upstream_id":"u2"}`)); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Update(ctx, "routes", "r2", raw(`{"uri":"/b","upstream_id":"u3"}`)); err == nil {
				t.Fatal("missing upstream accepted")
			}
			err := c.Delete(ctx, "upstreams", "u2")
			var ge *GatewayError
			if !errors.As(err, &ge) || !strings.Contains(ge.Message, "route [r1] is still using it") {
				t.Fatalf("delete in use: %v", err)
			}
			if err := c.Delete(ctx, "upstreams", "u1"); err != nil {
				t.Fatal(err)
			}
			if err := c.Delete(ctx, "upstreams", "u1"); !errors.As(err, &ge) || ge.Status != 404 {
				t.Fatalf("delete again: %v", err)
			}
		})
	}
}

func value(t *testing.T, c *APISIXClient, kind, id string) map[string]any {
	t.Helper()
	body, err := c.Get(context.Background(), kind, id)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := obj(t, body)["value"].(map[string]any)
	return v
}

func raw(s string) json.RawMessage { return json.RawMessage(s) }

func TestStoreAdminSealsSecretManagerCredentials(t *testing.T) {
	sealer := sealing.New("test-passphrase-for-the-store-admin")
	c, store := storeClient(t, sealer)
	ctx := context.Background()
	if _, err := c.CreateWithID(ctx, "secrets/vault", "1", json.RawMessage(`{"uri":"http://v","prefix":"kv","token":"hvs.PLAIN"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateWithID(ctx, "secrets/aws", "1", json.RawMessage(`{"region":"r","access_key_id":"AK","secret_access_key":"$env://AWS_SECRET"}`)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(store.kinds["secrets"]["vault/1"]), "hvs.PLAIN") {
		t.Fatalf("a credential is stored in clear: %s", store.kinds["secrets"]["vault/1"])
	}
	token, _ := obj(t, store.kinds["secrets"]["vault/1"])["token"].(string)
	if opened, err := sealer.Open(token); err != nil || opened != "hvs.PLAIN" {
		t.Fatalf("opened %q %v", opened, err)
	}
	// a reference is not a secret: it stays as it is
	if obj(t, store.kinds["secrets"]["aws/1"])["secret_access_key"] != "$env://AWS_SECRET" {
		t.Fatalf("reference %s", store.kinds["secrets"]["aws/1"])
	}

	// what is read back is sealed, never the credential
	body, err := c.Get(ctx, "secrets/vault", "1")
	if err != nil || strings.Contains(string(body), "hvs.PLAIN") {
		t.Fatalf("read back %s %v", body, err)
	}
	list, err := c.List(ctx, "secrets/vault")
	if err != nil || strings.Contains(string(list.List[0].Value), "hvs.PLAIN") {
		t.Fatalf("listed %+v %v", list, err)
	}

	// a write that sends the sealed value back keeps it; a new one is sealed
	read := obj(t, body)["value"].(map[string]any)
	read["prefix"] = "kv2"
	again, _ := json.Marshal(read)
	if _, err := c.CreateWithID(ctx, "secrets/vault", "1", again); err != nil {
		t.Fatal(err)
	}
	if obj(t, store.kinds["secrets"]["vault/1"])["token"] != token {
		t.Fatal("the sealed credential sent back was not kept")
	}
	if _, err := c.Patch(ctx, "secrets/vault", "1", json.RawMessage(`{"token":"hvs.NEW"}`)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(store.kinds["secrets"]["vault/1"]), "hvs.NEW") {
		t.Fatal("a patched credential is stored in clear")
	}

	// without a sealer the credential is kept as it was sent (the gateway-api
	// warns at start that GATEWAY_CONFIG_KEY is not set)
	plain, plainStore := storeClient(t, nil)
	if _, err := plain.CreateWithID(ctx, "secrets/vault", "1", json.RawMessage(`{"uri":"http://v","prefix":"kv","token":"t"}`)); err != nil {
		t.Fatal(err)
	}
	if obj(t, plainStore.kinds["secrets"]["vault/1"])["token"] != "t" {
		t.Fatal("without a sealer the credential must be kept")
	}
}
