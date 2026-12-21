package service

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
)

type fakeReplacer struct {
	env uuid.UUID
	all map[string]map[string]json.RawMessage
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
	if _, ok := store.all["stream_routes"]; ok {
		t.Fatal("stream_routes is not a gateway kind")
	}
	// Every kind is present, empty or not: absent ones are emptied.
	if m, ok := store.all["upstreams"]; !ok || len(m) != 0 {
		t.Fatalf("upstreams: %v", m)
	}
}
