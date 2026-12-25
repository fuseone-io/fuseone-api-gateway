// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/config"
)

// fakeSecretsAdmin is the secrets resource of an APISIX Admin API.
type fakeSecretsAdmin struct {
	mu   sync.Mutex
	objs map[string]map[string]any // "vault/prod" -> value
}

func (f *fakeSecretsAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/apisix/admin/secrets")
	path = strings.TrimPrefix(path, "/")
	switch r.Method {
	case http.MethodGet:
		if path == "" {
			list := []map[string]any{}
			for id, v := range f.objs {
				list = append(list, map[string]any{"key": "/apisix/secrets/" + id, "value": v})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"list": list, "total": len(list)})
			return
		}
		v, ok := f.objs[path]
		if !ok {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"message":"Key not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"key": "/apisix/secrets/" + path, "value": v})
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		var v map[string]any
		_ = json.Unmarshal(body, &v)
		v["id"] = path
		f.objs[path] = v
		_ = json.NewEncoder(w).Encode(map[string]any{"key": "/apisix/secrets/" + path, "value": v})
	case http.MethodDelete:
		delete(f.objs, path)
		_, _ = w.Write([]byte(`{"deleted":"1"}`))
	}
}

func secretManagerRouter(t *testing.T) (*gin.Engine, *fakeSecretsAdmin, *fakeAuditor) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	admin := &fakeSecretsAdmin{objs: map[string]map[string]any{}}
	srv := httptest.NewServer(admin)
	t.Cleanup(srv.Close)
	audit := &fakeAuditor{}
	h := NewGatewaySecretManagerHandler(fallbackRegistry(&config.APISIXConfig{AdminURL: srv.URL}), audit)
	r := gin.New()
	g := r.Group("/secret-managers")
	g.GET("", h.List)
	g.POST("/:type/:name", h.Create)
	g.PUT("/:type/:name", h.Save)
	g.DELETE("/:type/:name", h.Delete)
	return r, admin, audit
}

func TestGatewaySecretManagersAreGatewaySecrets(t *testing.T) {
	r, admin, audit := secretManagerRouter(t)

	w := call(r, "PUT", "/secret-managers/vault/prod",
		`{"desc":"Production","config":{"uri":"https://vault.example.com","prefix":"kv/apisix","token":"hvs.secret","namespace":"team"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	stored := admin.objs["vault/prod"]
	if stored["token"] != "hvs.secret" || stored["uri"] != "https://vault.example.com" || stored["desc"] != "Production" {
		t.Fatalf("stored %v", stored)
	}
	if strings.Contains(w.Body.String(), "hvs.secret") {
		t.Fatalf("the token went back to the browser: %s", w.Body)
	}

	// an edit without the token keeps it
	w = call(r, "PUT", "/secret-managers/vault/prod",
		`{"config":{"uri":"https://vault2.example.com","prefix":"kv/apisix"}}`)
	if w.Code != http.StatusOK || admin.objs["vault/prod"]["token"] != "hvs.secret" ||
		admin.objs["vault/prod"]["uri"] != "https://vault2.example.com" {
		t.Fatalf("edit: %d %v", w.Code, admin.objs["vault/prod"])
	}

	w = call(r, "PUT", "/secret-managers/gcp/main",
		`{"config":{"auth_config":{"client_email":"sa@p.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\nX","project_id":"p"}}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("gcp: %d %s", w.Code, w.Body)
	}
	w = call(r, "PUT", "/secret-managers/aws/main",
		`{"config":{"region":"us-east-1","access_key_id":"AKIA","secret_access_key":"$env://AWS_SECRET"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("aws: %d %s", w.Code, w.Body)
	}

	w = call(r, "GET", "/secret-managers", "")
	body := w.Body.String()
	if w.Code != http.StatusOK || strings.Contains(body, "hvs.secret") || strings.Contains(body, "PRIVATE KEY") {
		t.Fatalf("list leaks a secret: %s", body)
	}
	var list struct {
		Data []struct {
			ID         string         `json:"id"`
			Type       string         `json:"type"`
			Name       string         `json:"name"`
			Desc       string         `json:"desc"`
			Config     map[string]any `json:"config"`
			SecretsSet []string       `json:"secrets_set"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if len(list.Data) != 3 {
		t.Fatalf("list %s", body)
	}
	byID := map[string]int{}
	for i, m := range list.Data {
		byID[m.ID] = i
	}
	vault := list.Data[byID["vault/prod"]]
	if vault.Type != "vault" || vault.Name != "prod" || vault.Config["uri"] != "https://vault2.example.com" ||
		len(vault.SecretsSet) != 1 || vault.SecretsSet[0] != "token" {
		t.Fatalf("vault %+v", vault)
	}
	// a reference is not a secret: it stays visible
	if aws := list.Data[byID["aws/main"]]; aws.Config["secret_access_key"] != "$env://AWS_SECRET" {
		t.Fatalf("aws %+v", aws)
	}
	if gcp := list.Data[byID["gcp/main"]]; gcp.Config["auth_config"].(map[string]any)["client_email"] == nil {
		t.Fatalf("gcp %+v", gcp)
	}

	if w = call(r, "DELETE", "/secret-managers/vault/prod", ""); w.Code != http.StatusOK {
		t.Fatalf("delete: %d", w.Code)
	}
	if _, ok := admin.objs["vault/prod"]; ok {
		t.Fatal("not deleted")
	}
	if got := strings.Join(audit.actions, ","); got != "UPDATE,UPDATE,UPDATE,UPDATE,DELETE" {
		t.Fatalf("audit %s", got)
	}
}

func TestGatewaySecretManagersAreValidated(t *testing.T) {
	r, admin, _ := secretManagerRouter(t)
	for path, body := range map[string]string{
		"/secret-managers/env/x":        `{"config":{}}`,
		"/secret-managers/vault/bad id": `{"config":{"uri":"https://v","prefix":"p","token":"t"}}`,
		"/secret-managers/vault/a":      `{"config":{"uri":"ftp://v","prefix":"p","token":"t"}}`,
		"/secret-managers/vault/b":      `{"config":{"uri":"https://v","token":"t"}}`,
		"/secret-managers/vault/c":      `{"config":{"uri":"https://v","prefix":"p"}}`,
		"/secret-managers/aws/d":        `{"config":{"access_key_id":"a","secret_access_key":"s"}}`,
		"/secret-managers/gcp/e":        `{"config":{"auth_config":{"client_email":"a"}}}`,
		"/secret-managers/gcp/f":        `{"config":{"auth_config":"x"}}`,
		"/secret-managers/gcp/h":        `{"config":{"auth_file":""}}`,
		"/secret-managers/vault/g":      `not json`,
	} {
		if w := call(r, "PUT", strings.ReplaceAll(path, " ", "%20"), body); w.Code != http.StatusBadRequest {
			t.Errorf("%s %s: %d %s", path, body, w.Code, w.Body)
		}
	}
	if len(admin.objs) != 0 {
		t.Fatalf("stored %v", admin.objs)
	}
}

// A credential left out is kept; one listed in "clear" is removed.
func TestAnOptionalCredentialCanBeRemoved(t *testing.T) {
	r, admin, _ := secretManagerRouter(t)
	w := call(r, "PUT", "/secret-managers/aws/prod",
		`{"config":{"region":"us-east-1","access_key_id":"AKIA1","secret_access_key":"s3cret","session_token":"tok"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	w = call(r, "PUT", "/secret-managers/aws/prod",
		`{"config":{"region":"us-east-1","access_key_id":"AKIA1"},"clear":["session_token"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", w.Code, w.Body)
	}
	stored := admin.objs["aws/prod"]
	if _, has := stored["session_token"]; has {
		t.Fatalf("session token kept: %v", stored)
	}
	if stored["secret_access_key"] != "s3cret" {
		t.Fatalf("the other credential went away: %v", stored)
	}
	// a required credential cannot be cleared
	w = call(r, "PUT", "/secret-managers/aws/prod",
		`{"config":{"region":"us-east-1","access_key_id":"AKIA1"},"clear":["secret_access_key"]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("cleared a required credential: %d %s", w.Code, w.Body)
	}
	if admin.objs["aws/prod"]["secret_access_key"] != "s3cret" {
		t.Fatal("the refused edit changed the manager")
	}
	// only credentials can be named
	w = call(r, "PUT", "/secret-managers/aws/prod",
		`{"config":{"region":"us-east-1","access_key_id":"AKIA1"},"clear":["region"]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("clear of a setting: %d", w.Code)
	}
}

// A GCP manager may read its service account from a file on the gateway
// (auth_file) rather than carry it (auth_config); editing it keeps working.
func TestAGCPManagerWithAnAuthFileCanBeEdited(t *testing.T) {
	r, admin, _ := secretManagerRouter(t)
	admin.objs["gcp/prod"] = map[string]any{"id": "gcp/prod", "auth_file": "/etc/gcp/sa.json", "ssl_verify": true}
	w := call(r, "PUT", "/secret-managers/gcp/prod", `{"config":{"auth_file":"/etc/gcp/sa.json","ssl_verify":false}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", w.Code, w.Body)
	}
	if got := admin.objs["gcp/prod"]; got["auth_file"] != "/etc/gcp/sa.json" || got["ssl_verify"] != false {
		t.Fatalf("stored %v", got)
	}
	if w := call(r, "PUT", "/secret-managers/gcp/new", `{"config":{"auth_file":"/etc/gcp/other.json"}}`); w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
}

// A GCP manager moves between carrying its service account (auth_config) and
// reading it from a file on the gateway (auth_file): never both, since the
// gateway would use auth_config and ignore the file.
func TestAGCPManagerSwitchesBetweenAuthConfigAndAuthFile(t *testing.T) {
	r, admin, _ := secretManagerRouter(t)
	sa := `{"client_email":"sa@p.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\nX","project_id":"p"}`
	if w := call(r, "PUT", "/secret-managers/gcp/prod", `{"config":{"auth_config":`+sa+`}}`); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}

	// both at once is refused, also with the stored key carried over
	for _, body := range []string{
		`{"config":{"auth_config":` + sa + `,"auth_file":"/etc/gcp/sa.json"}}`,
		`{"config":{"auth_config":{"client_email":"sa@p.iam.gserviceaccount.com","project_id":"p"},"auth_file":"/etc/gcp/sa.json"}}`,
	} {
		if w := call(r, "PUT", "/secret-managers/gcp/prod", body); w.Code != http.StatusBadRequest {
			t.Fatalf("both: %d %s", w.Code, w.Body)
		}
	}
	if _, has := admin.objs["gcp/prod"]["auth_file"]; has {
		t.Fatalf("a refused edit changed the manager: %v", admin.objs["gcp/prod"])
	}

	// to the file: the stored key goes away
	if w := call(r, "PUT", "/secret-managers/gcp/prod", `{"config":{"auth_file":"/etc/gcp/sa.json"}}`); w.Code != http.StatusOK {
		t.Fatalf("to file: %d %s", w.Code, w.Body)
	}
	got := admin.objs["gcp/prod"]
	if _, has := got["auth_config"]; has || got["auth_file"] != "/etc/gcp/sa.json" {
		t.Fatalf("to file stored %v", got)
	}

	// back to a service account: it must bring its key, there is none to keep
	if w := call(r, "PUT", "/secret-managers/gcp/prod",
		`{"config":{"auth_config":{"client_email":"sa@p.iam.gserviceaccount.com","project_id":"p"}}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("no key: %d %s", w.Code, w.Body)
	}
	if w := call(r, "PUT", "/secret-managers/gcp/prod", `{"config":{"auth_config":`+sa+`}}`); w.Code != http.StatusOK {
		t.Fatalf("to account: %d %s", w.Code, w.Body)
	}
	got = admin.objs["gcp/prod"]
	if _, has := got["auth_file"]; has || got["auth_config"] == nil {
		t.Fatalf("to account stored %v", got)
	}
}

// Adding a manager (POST) never replaces one: the name is checked on the
// server, not only against the list the browser has.
func TestCreatingASecretManagerNeverReplacesOne(t *testing.T) {
	r, admin, audit := secretManagerRouter(t)
	vault := `{"config":{"uri":"https://vault.example.com","prefix":"kv","token":"first"}}`
	w := call(r, "POST", "/secret-managers/vault/prod", vault)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "first") {
		t.Fatalf("the token went back to the browser: %s", w.Body)
	}
	w = call(r, "POST", "/secret-managers/vault/prod", strings.Replace(vault, "first", "second", 1))
	if w.Code != http.StatusConflict {
		t.Fatalf("second create: %d %s", w.Code, w.Body)
	}
	if admin.objs["vault/prod"]["token"] != "first" {
		t.Fatalf("the manager was replaced: %v", admin.objs["vault/prod"])
	}
	// the same name with another type is another manager
	if w := call(r, "POST", "/secret-managers/aws/prod",
		`{"config":{"region":"us-east-1","access_key_id":"A","secret_access_key":"s"}}`); w.Code != http.StatusCreated {
		t.Fatalf("aws create: %d %s", w.Code, w.Body)
	}
	// a create is validated like an edit, and keeps nothing from elsewhere
	if w := call(r, "POST", "/secret-managers/vault/other", `{"config":{"uri":"https://v","prefix":"kv"}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("create without token: %d %s", w.Code, w.Body)
	}
	if got := strings.Join(audit.actions, ","); got != "CREATE,CREATE" {
		t.Fatalf("audit %s", got)
	}
}

// With workload identity a manager carries no credentials: the data plane
// takes its identity from where it runs.
func TestWorkloadIdentityManagersCarryNoCredentials(t *testing.T) {
	r, admin, _ := secretManagerRouter(t)
	for path, body := range map[string]string{
		"/secret-managers/vault/a": `{"config":{"auth_method":"workload_identity","uri":"https://v","prefix":"kv"}}`,
		"/secret-managers/vault/b": `{"config":{"auth_method":"workload_identity","uri":"https://v","prefix":"kv","role":"gw","token":"t"}}`,
		"/secret-managers/aws/c":   `{"config":{"auth_method":"workload_identity","region":"us-east-1","access_key_id":"AK","secret_access_key":"s"}}`,
		"/secret-managers/aws/d":   `{"config":{"auth_method":"workload_identity"}}`,
		"/secret-managers/gcp/e":   `{"config":{"auth_method":"workload_identity","auth_file":"/etc/sa.json"}}`,
		"/secret-managers/gcp/f":   `{"config":{"auth_method":"workload_identity","auth_config":{"client_email":"a","private_key":"k","project_id":"p"}}}`,
		"/secret-managers/aws/g":   `{"config":{"auth_method":"magic","region":"us-east-1"}}`,
	} {
		if w := call(r, "PUT", path, body); w.Code != http.StatusBadRequest {
			t.Errorf("%s %s: %d %s", path, body, w.Code, w.Body)
		}
	}
	if len(admin.objs) != 0 {
		t.Fatalf("stored %v", admin.objs)
	}
	for path, body := range map[string]string{
		"/secret-managers/vault/k8s": `{"config":{"auth_method":"workload_identity","uri":"https://v","prefix":"kv","role":"gw","auth_mount":"kubernetes"}}`,
		"/secret-managers/aws/irsa":  `{"config":{"auth_method":"workload_identity","region":"us-east-1","role_arn":"arn:aws:iam::1:role/r"}}`,
		"/secret-managers/gcp/gke":   `{"config":{"auth_method":"workload_identity","project_id":"p"}}`,
		"/secret-managers/gcp/any":   `{"config":{"auth_method":"workload_identity"}}`,
	} {
		if w := call(r, "PUT", path, body); w.Code != http.StatusOK {
			t.Errorf("%s %s: %d %s", path, body, w.Code, w.Body)
		}
	}
	if got := admin.objs["vault/k8s"]; got["auth_method"] != "workload_identity" || got["role"] != "gw" {
		t.Fatalf("stored %v", got)
	}

	// moving to workload identity drops the stored credentials
	if w := call(r, "PUT", "/secret-managers/aws/prod",
		`{"config":{"region":"us-east-1","access_key_id":"AKIA1","secret_access_key":"s3cret","session_token":"tok"}}`); w.Code != http.StatusOK {
		t.Fatalf("static: %d %s", w.Code, w.Body)
	}
	if w := call(r, "PUT", "/secret-managers/aws/prod",
		`{"config":{"auth_method":"workload_identity","region":"us-east-1","access_key_id":""}}`); w.Code != http.StatusOK {
		t.Fatalf("to workload identity: %d %s", w.Code, w.Body)
	}
	got := admin.objs["aws/prod"]
	for _, k := range []string{"access_key_id", "secret_access_key", "session_token"} {
		if _, has := got[k]; has {
			t.Fatalf("%s kept: %v", k, got)
		}
	}
	// and back: credentials are needed again, none are kept
	if w := call(r, "PUT", "/secret-managers/aws/prod", `{"config":{"region":"us-east-1","access_key_id":"AKIA1"}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("static without a secret: %d %s", w.Code, w.Body)
	}
}

func TestManagerRejectsAmbiguousAuthMethodBeforeReplacingCredentials(t *testing.T) {
	for _, method := range []string{`" workload_identity "`, `true`, `["workload_identity"]`} {
		t.Run(method, func(t *testing.T) {
			r, admin, _ := secretManagerRouter(t)
			const path = "/secret-managers/aws/prod"
			if w := call(r, "PUT", path, `{"config":{"region":"us-east-1","access_key_id":"AK","secret_access_key":"test"}}`); w.Code != http.StatusOK {
				t.Fatal(w.Code)
			}
			body := `{"config":{"auth_method":` + method + `,"region":"us-east-1"`
			if method != `" workload_identity "` {
				body += `,"access_key_id":"AK"`
			}
			if w := call(r, "PUT", path, body+"}}"); w.Code != http.StatusBadRequest {
				t.Errorf("invalid auth_method accepted: %d", w.Code)
			}
			got := admin.objs["aws/prod"]
			if got["secret_access_key"] != "test" || got["auth_method"] != nil {
				t.Error("invalid edit replaced the stored manager")
			}
		})
	}
}
