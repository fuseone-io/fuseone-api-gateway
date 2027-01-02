// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/apiv1"
	"github.com/fuseone/api-gateway/internal/handler"
	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// exchange is /api/v1 as the server runs it, on a throwaway database,
// with every request and response checked against the contract.
type exchange struct {
	t    *testing.T
	s    *spec
	r    *gin.Engine
	pool *pgxpool.Pool
	env  uuid.UUID
	seen map[string]bool
}

func newExchange(t *testing.T) *exchange {
	t.Helper()
	pool, _ := testdb.Pool(t)
	env := testdb.Env(t, pool, "contract")
	if _, err := pool.Exec(context.Background(),
		`UPDATE environments SET is_default = (id = $1), engine = 'fuseone-gw'`, env); err != nil {
		t.Fatal(err)
	}
	nop := zap.NewNop()
	envs := repository.NewEnvironmentRepository(pool)
	registry := service.NewAPISIXClientRegistry(envs, nop)
	store := repository.NewGatewayConfigRepository(pool)
	registry.SetStore(store)
	audit := middleware.NewAuditLogger(repository.NewAuditRepository(pool), nop)
	tokens := repository.NewAPITokenRepository(pool)
	apis := service.NewApiDefinitionService(repository.NewApiDefinitionRepository(pool),
		repository.NewApiDeploymentRepository(pool), registry, nil, nop)
	// As in the gateway API.
	store.SetChangeGuard(apis.CheckAdheredAPIs)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	apiv1.Mount(r, middleware.RequireAuthOrToken(contractSecret, tokens, nop), apiv1.Deps{
		Auth:     handler.NewAuthHandler(nil, repository.NewUserRepository(pool), audit, nop),
		Tokens:   handler.NewAPITokenHandler(tokens, audit, nop),
		Accounts: handler.NewServiceAccountHandler(repository.NewServiceAccountRepository(pool), tokens, audit, nop),
		APIs:     handler.NewApiDefinitionHandler(apis, audit),
		Plans: handler.NewPlanHandler(service.NewPlanService(repository.NewPlanRepository(pool)),
			repository.NewApiDefinitionRepository(pool), audit, nop),
		Envs:     envs,
		Registry: registry,
		Audit:    audit,
		Logger:   nop,
	})
	return &exchange{t: t, s: loadSpec(t), r: r, pool: pool, env: env, seen: map[string]bool{}}
}

// user creates an active user with a role of its own, and a session. The
// name is made unique: the database may already hold it.
func (x *exchange) user(name string, perms ...string) (uuid.UUID, string) {
	x.t.Helper()
	name += "-" + uuid.NewString()[:8]
	raw, _ := json.Marshal(perms)
	var id uuid.UUID
	if err := x.pool.QueryRow(context.Background(), `WITH r AS (
			INSERT INTO roles (name, permissions) VALUES ($1, $2) RETURNING id)
		INSERT INTO users (username, display_name, role_id) SELECT $1, $1, id FROM r RETURNING id`,
		name, raw).Scan(&id); err != nil {
		x.t.Fatal(err)
	}
	claims := middleware.JWTClaims{UserID: id, Username: name, Role: name, Permissions: perms,
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(contractSecret))
	if err != nil {
		x.t.Fatal(err)
	}
	return id, tok
}

type reply struct {
	status int
	body   []byte
	header http.Header
}

func (r reply) data(t *testing.T) map[string]any {
	t.Helper()
	var b struct{ Data map[string]any }
	if err := json.Unmarshal(r.body, &b); err != nil {
		t.Fatalf("%s: %v", r.body, err)
	}
	return b.Data
}

// call sends a request as a client would, checks the exchange against the
// contract and the status against want.
func (x *exchange) call(method, path, bearer, env string, body any, want int) reply {
	x.t.Helper()
	return x.callWith(method, path, bearer, env, nil, body, want)
}

// callWith is call, with more request headers.
func (x *exchange) callWith(method, path, bearer, env string, headers map[string]string, body any, want int) reply {
	x.t.Helper()
	var raw []byte
	if body != nil {
		if s, ok := body.(string); ok {
			raw = []byte(s)
		} else {
			raw, _ = json.Marshal(body)
		}
	}
	req := httptest.NewRequest(method, base+path, bytes.NewReader(raw))
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if env != "" {
		req.Header.Set("X-Environment-ID", env)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	x.r.ServeHTTP(w, req)
	if w.Code != want {
		x.t.Errorf("%s %s: %d, want %d", method, path, w.Code, want)
	}
	if method == "POST" && path == "/api-tokens" && w.Code == 201 && w.Header().Get("Cache-Control") != "no-store" {
		x.t.Error("the token response requires Cache-Control: no-store")
	}
	var sent []byte
	if json.Valid(raw) {
		sent = raw
	}
	if key := x.s.checkExchange(x.t, method, base+path, sent, w.Code, w.Header(), w.Body.Bytes()); key != "" {
		x.seen[key] = true
	}
	return reply{status: w.Code, body: w.Body.Bytes(), header: w.Header()}
}

// certificate is a throwaway self-signed certificate and its key, in PEM.
func certificate(t *testing.T, host string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host},
		DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

func TestEveryOperationAnswersAsTheContractSays(t *testing.T) {
	x := newExchange(t)
	t.Cleanup(func() {
		var missing []string
		for _, k := range x.s.keys() {
			if !x.seen[k] {
				missing = append(missing, k)
			}
		}
		if len(missing) > 0 && !t.Failed() {
			t.Errorf("operations the test never exercised: %v", missing)
		}
	})
	_, admin := x.user("admin", "*")
	env := x.env.String()

	// The contract itself, without credentials.
	x.call("GET", "/openapi.yaml", "", "", nil, 200)

	t.Run("identity and API tokens", func(t *testing.T) {
		x.call("GET", "/auth/me", "", "", nil, 401)
		me := x.call("GET", "/auth/me", admin, "", nil, 200).data(t)
		if u, _ := me["username"].(string); !strings.HasPrefix(u, "admin-") {
			t.Errorf("me %v", me)
		}
		expires := time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
		x.call("POST", "/api-tokens", admin, "", map[string]any{"name": "", "permissions": []string{"routes:read"}, "expires_at": expires}, 400)
		created := x.call("POST", "/api-tokens", admin, "", map[string]any{
			"name": "terraform", "description": "contract", "permissions": []string{"routes:read"}, "expires_at": expires}, 201).data(t)
		token, _ := created["token"].(string)
		id, _ := created["id"].(string)
		if !strings.HasPrefix(token, "fogw_") || id == "" {
			t.Fatal("the token response lacks an ID or a secret in the expected format")
		}
		x.call("GET", "/api-tokens", admin, "", nil, 200)
		x.call("GET", "/api-tokens/"+id, admin, "", nil, 200)
		x.call("GET", "/api-tokens/"+uuid.NewString(), admin, "", nil, 404)
		x.call("GET", "/api-tokens?owner_id=nope", admin, "", nil, 400)
		// A token acts with what it shares with its owner's role, and
		// cannot mint tokens.
		mine := x.call("GET", "/auth/me", token, "", nil, 200).data(t)
		if perms, _ := mine["permissions"].([]any); len(perms) != 1 || perms[0] != "routes:read" {
			t.Errorf("a token acts with %v", mine["permissions"])
		}
		if grants, _ := mine["api_token_grants"].([]any); len(grants) != 0 {
			t.Errorf("a token can grant %v", grants)
		}
		x.call("POST", "/api-tokens", token, "", map[string]any{"name": "again", "permissions": []string{"routes:read"}, "expires_at": expires}, 403)
		x.call("GET", "/gateway/routes", token, env, nil, 200)
		x.call("POST", "/gateway/routes", token, env, map[string]any{"uri": "/denied"}, 403)
		x.call("DELETE", "/api-tokens/"+id, admin, "", nil, 200)
		x.call("GET", "/auth/me", token, "", nil, 401)
	})

	t.Run("environments", func(t *testing.T) {
		list := x.call("GET", "/environments", admin, "", nil, 200)
		if !bytes.Contains(list.body, []byte(env)) {
			t.Errorf("environments %s", list.body)
		}
		x.call("GET", "/environments/"+env, admin, "", nil, 200)
		x.call("GET", "/environments/"+uuid.NewString(), admin, "", nil, 404)
		x.call("GET", "/environments/not-an-id", admin, "", nil, 400)
		// The environment a request names must be one: an automation
		// never writes the default one by mistake.
		x.call("GET", "/gateway/routes", admin, "not-an-id", nil, 400)
		x.call("GET", "/gateway/routes", admin, uuid.NewString(), nil, 404)
		x.call("GET", "/gateway/routes", admin, "", nil, 200)
	})

	cert, key := certificate(t, "contract.example")
	upstream := map[string]any{"type": "roundrobin", "nodes": map[string]any{"127.0.0.1:8080": 1}}
	resources := []struct {
		path            string
		create, replace map[string]any
		patch, invalid  any
	}{
		{"routes", map[string]any{"uri": "/contract", "upstream": upstream}, map[string]any{"uri": "/contract-2", "upstream": upstream},
			map[string]any{"desc": "patched"}, map[string]any{"uri": "/dangling", "upstream_id": "missing"}},
		{"services", map[string]any{"name": "contract", "upstream": upstream}, map[string]any{"name": "contract-2", "upstream": upstream},
			map[string]any{"desc": "patched"}, []any{1}},
		{"upstreams", upstream, map[string]any{"type": "roundrobin", "nodes": map[string]any{"127.0.0.1:8081": 1}},
			map[string]any{"desc": "patched"}, []any{1}},
		{"consumers", map[string]any{"username": "contract"}, map[string]any{"username": "contract", "desc": "replaced"},
			map[string]any{"desc": "patched"}, []any{1}},
		{"consumer-groups", map[string]any{"plugins": map[string]any{}}, map[string]any{"plugins": map[string]any{}, "desc": "replaced"},
			map[string]any{"desc": "patched"}, []any{1}},
		{"ssls", map[string]any{"cert": cert, "key": key, "snis": []string{"contract.example"}}, map[string]any{"cert": cert, "key": key, "snis": []string{"contract.example"}},
			map[string]any{"status": 1}, []any{1}},
		{"plugin-configs", map[string]any{"plugins": map[string]any{}}, map[string]any{"plugins": map[string]any{}, "desc": "replaced"},
			map[string]any{"desc": "patched"}, []any{1}},
		{"stream-routes", map[string]any{"server_port": 9100, "upstream": upstream}, map[string]any{"server_port": 9101, "upstream": upstream},
			map[string]any{"desc": "patched"}, []any{1}},
	}
	for _, res := range resources {
		t.Run("gateway "+res.path, func(t *testing.T) {
			p := "/gateway/" + res.path
			x.call("POST", p, admin, env, res.invalid, 400)
			node := x.call("POST", p, admin, env, res.create, 201).data(t)
			value, _ := node["value"].(map[string]any)
			id, _ := value["id"].(string)
			if id == "" {
				t.Fatalf("created %v", node)
			}
			x.call("GET", p, admin, env, nil, 200)
			x.call("GET", p+"/"+id, admin, env, nil, 200)
			x.call("PUT", p+"/"+id, admin, env, res.replace, 200)
			x.call("PATCH", p+"/"+id, admin, env, res.patch, 200)
			x.call("DELETE", p+"/"+id, admin, env, nil, 200)
			x.call("GET", p+"/"+id, admin, env, nil, 404)
			x.call("DELETE", p+"/"+id, admin, env, nil, 404)
			x.call("PATCH", p+"/"+id, admin, env, res.patch, 404)
			// PUT creates the resource under the ID the client chose.
			chosen := "contract-" + res.path
			if res.path == "consumers" {
				chosen = "contract" // a consumer's ID is its username
			}
			x.call("PUT", p+"/"+chosen, admin, env, res.create, 200)
			x.call("GET", p+"/"+chosen, admin, env, nil, 200)
			x.call("DELETE", p+"/"+chosen, admin, env, nil, 200)
		})
	}

	t.Run("service accounts", func(t *testing.T) {
		var role string
		if err := x.pool.QueryRow(context.Background(), `INSERT INTO roles (name, permissions)
			VALUES ('contract-automation', '["routes:read"]') RETURNING id`).Scan(&role); err != nil {
			t.Fatal(err)
		}
		x.call("GET", "/service-accounts", admin, "", nil, 200)
		x.call("POST", "/service-accounts", admin, "", map[string]any{"username": "", "display_name": "x", "role_id": role}, 400)
		sa := x.call("POST", "/service-accounts", admin, "", map[string]any{
			"username": "contract-ci", "display_name": "Contract CI", "description": "pipelines", "role_id": role}, 201).data(t)
		id, _ := sa["id"].(string)
		if id == "" || sa["status"] != "active" {
			t.Fatalf("created %v", sa)
		}
		x.call("POST", "/service-accounts", admin, "", map[string]any{"username": "contract-ci", "display_name": "x", "role_id": role}, 409)
		p := "/service-accounts/" + id
		x.call("GET", p, admin, "", nil, 200)
		x.call("GET", "/service-accounts/"+uuid.NewString(), admin, "", nil, 404)
		x.call("GET", "/service-accounts/not-an-id", admin, "", nil, 400)
		x.call("PATCH", p, admin, "", map[string]any{"description": "updated"}, 200)
		x.call("PATCH", p, admin, "", map[string]any{"status": "gone"}, 400)
		x.call("PATCH", "/service-accounts/"+uuid.NewString(), admin, "", map[string]any{"description": "x"}, 404)
		expires := time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
		x.call("POST", p+"/tokens", admin, "", map[string]any{"name": "ci", "permissions": []string{"*"}, "expires_at": expires}, 400)
		x.call("POST", p+"/tokens", admin, "", map[string]any{"name": "ci", "permissions": []string{"routes:write"}, "expires_at": expires}, 403)
		created := x.call("POST", p+"/tokens", admin, "", map[string]any{"name": "ci", "permissions": []string{"routes:read"}, "expires_at": expires}, 201).data(t)
		token, _ := created["token"].(string)
		tokenID, _ := created["id"].(string)
		x.call("GET", p+"/tokens", admin, "", nil, 200)
		x.call("GET", "/service-accounts/"+uuid.NewString()+"/tokens", admin, "", nil, 404)
		me := x.call("GET", "/auth/me", token, "", nil, 200).data(t)
		if me["kind"] != "service" {
			t.Errorf("me %v", me)
		}
		x.call("GET", "/gateway/routes", token, env, nil, 200)
		x.call("POST", "/service-accounts", token, "", map[string]any{"username": "x", "display_name": "x", "role_id": role}, 403)
		x.call("DELETE", p, admin, "", nil, 409)
		x.call("PATCH", p, admin, "", map[string]any{"status": "suspended"}, 200)
		x.call("POST", p+"/tokens", admin, "", map[string]any{"name": "ci", "permissions": []string{"routes:read"}, "expires_at": expires}, 409)
		x.call("GET", "/auth/me", token, "", nil, 401)
		x.call("DELETE", p+"/tokens/"+uuid.NewString(), admin, "", nil, 404)
		x.call("DELETE", p+"/tokens/"+tokenID, admin, "", nil, 200)
		x.call("DELETE", "/service-accounts/"+uuid.NewString(), admin, "", nil, 404)
		retired := x.call("DELETE", p, admin, "", nil, 200).data(t)
		if retired["status"] != "retired" {
			t.Errorf("retired %v", retired)
		}
	})

	t.Run("APIs", func(t *testing.T) {
		definition := json.RawMessage(`{"name":"orders","endpoint":{"nodes":{"example:80":1}},"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"/orders","methods":["GET"]}}]}`)
		x.call("POST", "/apis", admin, "", `{"name":"orders"}`, 400)
		api := x.call("POST", "/apis", admin, "", map[string]any{"name": "orders", "description": "contract", "definition": definition}, 201).data(t)
		id, _ := api["id"].(string)
		if id == "" {
			t.Fatalf("created %v", api)
		}
		x.call("GET", "/apis", admin, "", nil, 200)
		x.call("GET", "/apis/"+id, admin, "", nil, 200)
		x.call("GET", "/apis/"+uuid.NewString(), admin, "", nil, 404)
		x.call("GET", "/apis/not-an-id", admin, "", nil, 400)
		// What a request names that does not exist is not found, whatever
		// the request does with it.
		x.call("POST", "/apis/"+uuid.NewString()+"/deploy", admin, env, nil, 404)
		x.call("GET", "/apis/"+uuid.NewString()+"/deployments", admin, "", nil, 404)
		x.call("DELETE", "/apis/"+uuid.NewString(), admin, "", nil, 404)
		x.call("PUT", "/apis/"+id, admin, "", map[string]any{"name": "orders", "description": "updated", "definition": definition}, 200)
		x.call("POST", "/apis/"+id+"/deploy", admin, env, nil, 200)
		deployments := x.call("GET", "/apis/"+id+"/deployments", admin, "", nil, 200)
		if !bytes.Contains(deployments.body, []byte(env)) {
			t.Errorf("deployments %s", deployments.body)
		}
		// A deployment the gateway cannot run says why, as the client's error.
		bad := json.RawMessage(`{"name":"bad","endpoint":{"nodes":{"example:80":1}},"flows":[{"id":"f1","name":"x","entrypoint":{"uri":"/bad"},"policies":[{"id":"p1","name":"no-such-plugin","enabled":true,"config":{}}]}]}`)
		badAPI := x.call("POST", "/apis", admin, "", map[string]any{"name": "bad", "definition": bad}, 201).data(t)
		badID, _ := badAPI["id"].(string)
		x.call("POST", "/apis/"+badID+"/deploy", admin, env, nil, 422)
		x.call("DELETE", "/apis/"+badID, admin, "", nil, 200)
		// And so does one the gateway configuration refuses.
		dangling := json.RawMessage(`{"name":"dangling","endpoint":{"nodes":{"example:80":1}},"flows":[{"id":"f1","name":"x","entrypoint":{"uri":"/dangling"},"policies":[{"id":"p1","name":"ip-restriction","enabled":true,"config":{"whitelist":["$list://no-such-list"]}}]}]}`)
		danglingAPI := x.call("POST", "/apis", admin, "", map[string]any{"name": "dangling", "definition": dangling}, 201).data(t)
		danglingID, _ := danglingAPI["id"].(string)
		if refused := x.call("POST", "/apis/"+danglingID+"/deploy", admin, env, nil, 422); !bytes.Contains(refused.body, []byte("no-such-list")) {
			t.Errorf("refused without saying why: %s", refused.body)
		}
		x.call("DELETE", "/apis/"+danglingID, admin, "", nil, 200)
		x.call("DELETE", "/apis/"+id, admin, "", nil, 200)

		// The client names the definition, and sending it again converges.
		byKey := map[string]any{"name": "orders", "description": "by slug", "definition": definition}
		x.call("GET", "/apis/by-slug/contract-orders", admin, "", nil, 404)
		x.call("GET", "/apis/by-slug/Not-A-Slug", admin, "", nil, 400)
		x.call("PUT", "/apis/by-slug/Not-A-Slug", admin, "", byKey, 400)
		x.call("PUT", "/apis/by-slug/contract-orders", admin, "", `{"name":"orders"}`, 400)
		slugged := x.call("PUT", "/apis/by-slug/contract-orders", admin, "", byKey, 201).data(t)
		x.call("PUT", "/apis/by-slug/contract-orders", admin, "", byKey, 200)
		x.call("GET", "/apis/by-slug/contract-orders", admin, "", nil, 200)
		x.call("DELETE", "/apis/"+slugged["id"].(string), admin, "", nil, 200)
		x.call("GET", "/apis/by-slug/contract-orders", admin, "", nil, 404)
	})

	t.Run("plans and applications", func(t *testing.T) { exercisePlans(t, x, admin) })
	t.Run("plan subscriptions and keys", func(t *testing.T) { exerciseSubscriptions(t, x, admin) })
	t.Run("plan adhesion", func(t *testing.T) { exerciseAdhesion(t, x, admin) })

	if len(x.seen) == 0 {
		t.Fatal("nothing was exercised")
	}
}

// An operation that needs a person's session refuses every token, a
// personal one holding everything included.
func TestSessionOperationsRefuseEveryToken(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	expires := time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	created := x.call("POST", "/api-tokens", admin, "", map[string]any{
		"name": "everything", "permissions": []string{"*"}, "expires_at": expires}, 201).data(t)
	token, _ := created["token"].(string)
	checked := 0
	for _, op := range x.s.operations() {
		if op.Op["x-fuseone-session-required"] != true && op.Op["x-fuseone-access"] != "session" {
			continue
		}
		checked++
		w := send(x, op.Method, strings.TrimPrefix(concrete(op.Path), base), token, "{}")
		if w.Code != 403 {
			t.Errorf("%s with a personal token holding *: %d %s", op.key(), w.Code, w.Body)
		}
	}
	if checked < 6 {
		t.Errorf("%d operations need a session; service accounts add five writes", checked)
	}
}
