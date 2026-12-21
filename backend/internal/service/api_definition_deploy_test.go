package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// permissiveAdmin is an Admin API that stores nothing and accepts every write.
func permissiveAdmin(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.Method {
		case http.MethodGet:
			if strings.Count(strings.TrimPrefix(r.URL.Path, "/apisix/admin/"), "/") == 0 {
				_, _ = w.Write([]byte(`{"list":[],"total":0}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Key not found"}`))
		case http.MethodDelete:
			_, _ = w.Write([]byte(`{"deleted":"1"}`))
		default:
			if len(body) == 0 {
				body = []byte(`{}`)
			}
			_, _ = w.Write([]byte(`{"key":"` + r.URL.Path + `","value":` + string(body) + `}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Deploying without naming an environment deploys to the default one, and
// records the deployment there (it failed on a foreign key: the zero id).
func TestDeployWithoutAnEnvironmentIsRecordedOnTheDefault(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	admin := permissiveAdmin(t)
	var defaultEnv uuid.UUID
	if err := pool.QueryRow(ctx, `UPDATE environments SET admin_url = $1 WHERE is_default RETURNING id`,
		admin.URL).Scan(&defaultEnv); err != nil {
		t.Fatalf("default environment: %v", err)
	}
	registry := NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool),
		&config.APISIXConfig{AdminURL: "http://127.0.0.1:1"}, zap.NewNop())
	defs := repository.NewApiDefinitionRepository(pool)
	deployments := repository.NewApiDeploymentRepository(pool)
	svc := NewApiDefinitionService(defs, deployments, registry, nil, zap.NewNop())

	def := &model.ApiDefinition{
		Name:            "orders",
		SyncStatus:      "draft",
		Version:         "v1",
		LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"orders","context_path":"/orders",
			"endpoint":{"nodes":{"backend:80":1}},
			"flows":[{"id":"f1","name":"list","entrypoint":{"path":"/list","methods":["GET"]},"policies":[]}]}`),
	}
	if err := defs.Create(ctx, def); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Deploy(ctx, def.ID, uuid.Nil, nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	got, err := deployments.GetByAPIAndEnv(ctx, def.ID, defaultEnv)
	if err != nil || got == nil {
		t.Fatalf("no deployment recorded on the default environment: %v", err)
	}
	// deploying again keeps one record
	if _, err := svc.Deploy(ctx, def.ID, uuid.Nil, nil); err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	list, _ := deployments.ListByAPI(ctx, def.ID)
	if len(list) != 1 || list[0].EnvironmentID != defaultEnv {
		t.Fatalf("deployments %+v", list)
	}
}
