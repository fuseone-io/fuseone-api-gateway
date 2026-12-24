// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// memStore is the environment's configuration in memory, as the Postgres
// repository keeps it: kind -> id -> value.
type memStore struct {
	mu     sync.Mutex
	env    uuid.UUID
	kinds  map[string]map[string]json.RawMessage
	writes int
}

func newMemStore(env uuid.UUID) *memStore {
	return &memStore{env: env, kinds: map[string]map[string]json.RawMessage{}}
}

func (m *memStore) bucket(env uuid.UUID, kind string) map[string]json.RawMessage {
	if env != m.env {
		panic("wrong environment")
	}
	if m.kinds[kind] == nil {
		m.kinds[kind] = map[string]json.RawMessage{}
	}
	return m.kinds[kind]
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

func (m *memStore) List(_ context.Context, env uuid.UUID, kind string) ([]json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.list(env, kind), nil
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
	if _, err := c.GetPluginSchema(ctx, "key-auth"); err == nil {
		t.Fatal("schemas are the console's")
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
		old: {ID: old, AdminURL: srv.URL, Engine: EngineAPISIX},
	}}
	reg := NewAPISIXClientRegistry(envs, &config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
	store := newMemStore(gw)
	reg.SetRecorder(store)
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
	if store.kinds["routes"]["a"] == nil || store.kinds["global_rules"]["g"] == nil {
		t.Fatalf("store %v", store.kinds)
	}
	if len(apisix.objs) != 0 {
		t.Fatalf("APISIX was written: %v", apisix.objs)
	}
	// an environment on APISIX still writes to it
	o, err := reg.GetClient(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if o.admin(ctx) != nil {
		t.Fatal("an APISIX environment is served by the store")
	}
}
