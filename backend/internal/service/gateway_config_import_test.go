// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/sealing"
)

type fakeReplacer struct {
	env  uuid.UUID
	all  map[string]map[string]json.RawMessage
	have map[string]json.RawMessage // "kind/id" -> recorded value
}

func (f *fakeReplacer) Get(_ context.Context, _ uuid.UUID, kind, id string) (json.RawMessage, bool, error) {
	v, ok := f.have[kind+"/"+id]
	return v, ok, nil
}

func (f *fakeReplacer) ReplaceAll(_ context.Context, env uuid.UUID, all map[string]map[string]json.RawMessage) (int64, error) {
	f.env, f.all = env, all
	return 7, nil
}

func TestImportCopiesEveryGatewayResourceOfAnEnvironment(t *testing.T) {
	admin := &fakeAdmin{objs: map[string]map[string]any{
		"routes/1":                    {"id": "1", "uri": "/a"},
		"routes/2":                    {"id": "2", "uri": "/b"},
		"consumers/ann":               {"username": "ann"},
		"plugin_metadata/http-logger": {"id": "http-logger", "log_format": map[string]any{}},
		"stream_routes/9":             {"id": "9"},
		"protos/hello":                {"id": "hello", "content": "syntax = \"proto3\";"},
		"secrets/vault/1":             {"id": "vault/1", "uri": "http://vault:8200"},
	}}
	srv := httptest.NewServer(admin)
	defer srv.Close()
	c := NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
	store := &fakeReplacer{}
	env := uuid.New()

	rev, counts, err := ImportGatewayConfig(context.Background(), c, store, env)
	if err != nil {
		t.Fatal(err)
	}
	if rev != 7 || store.env != env {
		t.Fatalf("rev %d env %v", rev, store.env)
	}
	if len(store.all["routes"]) != 2 || counts["routes"] != 2 {
		t.Fatalf("routes: %v (counts %v)", store.all["routes"], counts)
	}
	if _, ok := store.all["consumers"]["ann"]; !ok {
		t.Fatalf("consumers keyed by username: %v", store.all["consumers"])
	}
	if _, ok := store.all["plugin_metadata"]["http-logger"]; !ok {
		t.Fatalf("plugin metadata: %v", store.all["plugin_metadata"])
	}
	if _, ok := store.all["secrets"]["vault/1"]; !ok {
		t.Fatalf("secret managers keyed by manager and id: %v", store.all["secrets"])
	}
	if _, ok := store.all["protos"]["hello"]; !ok {
		t.Fatalf("protos, for grpc-transcode: %v", store.all["protos"])
	}
	if _, ok := store.all["stream_routes"]["9"]; !ok {
		t.Fatalf("stream routes, for the stream proxy: %v", store.all["stream_routes"])
	}
	// Every kind is present, empty or not: absent ones are emptied.
	if m, ok := store.all["upstreams"]; !ok || len(m) != 0 {
		t.Fatalf("upstreams: %v", m)
	}
}

func TestImportFromAGatewayWithoutStreamProxy(t *testing.T) {
	admin := &fakeAdmin{noStream: true, objs: map[string]map[string]any{
		"routes/1": {"id": "1", "uri": "/a"},
	}}
	srv := httptest.NewServer(admin)
	defer srv.Close()
	c := NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
	store := &fakeReplacer{}
	if _, counts, err := ImportGatewayConfig(context.Background(), c, store, uuid.New()); err != nil {
		t.Fatal(err)
	} else if counts["routes"] != 1 || counts["stream_routes"] != 0 {
		t.Fatalf("counts %v", counts)
	}
	if m, ok := store.all["stream_routes"]; !ok || len(m) != 0 {
		t.Fatalf("stream routes emptied: %v", m)
	}
}

func TestImportKeepsTheRecordedCertificateKeys(t *testing.T) {
	admin := &fakeAdmin{objs: map[string]map[string]any{
		"ssls/s1": {"id": "s1", "cert": "CERT", "key": "PRIVATE", "snis": []any{"a"}},
		"ssls/s2": {"id": "s2", "cert": "NEW", "key": "PRIVATE2"},
	}}
	srv := httptest.NewServer(admin)
	defer srv.Close()
	c := NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
	store := &fakeReplacer{have: map[string]json.RawMessage{
		"ssls/s1": json.RawMessage(`{"id":"s1","cert":"CERT","key":"$sealed:v1:AAA"}`),
		// another certificate since: its old key must not be kept
		"ssls/s2": json.RawMessage(`{"id":"s2","cert":"OLD","key":"$sealed:v1:BBB"}`),
	}}
	if _, _, err := ImportGatewayConfig(context.Background(), c, store, uuid.New()); err != nil {
		t.Fatal(err)
	}
	var s1, s2 map[string]any
	_ = json.Unmarshal(store.all["ssls"]["s1"], &s1)
	_ = json.Unmarshal(store.all["ssls"]["s2"], &s2)
	if s1["key"] != "$sealed:v1:AAA" || s1["snis"] == nil {
		t.Fatalf("s1 %v", s1)
	}
	if _, has := s2["key"]; has {
		t.Fatalf("s2 kept a key for another certificate: %v", s2)
	}
}

func TestImportSealsSecretManagerCredentials(t *testing.T) {
	admin := &fakeAdmin{objs: map[string]map[string]any{
		"secrets/vault/1": {"id": "vault/1", "uri": "http://v", "prefix": "kv", "token": "hvs.PLAIN"},
	}}
	srv := httptest.NewServer(admin)
	defer srv.Close()
	c := NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
	sealer := sealing.New("config-key")
	c.SetSealer(sealer)
	store := &fakeReplacer{have: map[string]json.RawMessage{}}
	if _, _, err := ImportGatewayConfig(context.Background(), c, store, uuid.New()); err != nil {
		t.Fatal(err)
	}
	raw := store.all["secrets"]["vault/1"]
	if strings.Contains(string(raw), "hvs.PLAIN") {
		t.Fatalf("imported in clear: %s", raw)
	}
	var v map[string]any
	_ = json.Unmarshal(raw, &v)
	if plain, err := sealer.Open(v["token"].(string)); err != nil || plain != "hvs.PLAIN" {
		t.Fatalf("imported token %v (%v)", v["token"], err)
	}
}
