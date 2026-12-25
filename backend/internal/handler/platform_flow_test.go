// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

type fakeFlowStore struct {
	env   uuid.UUID
	items map[string]json.RawMessage
	// resources of other kinds, by kind then id
	others map[string]map[string]json.RawMessage
	// mu is the environment's lock: Write holds it while it checks
	mu sync.Mutex
	// duringCheck, when set, runs inside a Write's check
	duringCheck func()
	// fail, when set, fails every read and write
	fail error
}

func (f *fakeFlowStore) Write(_ context.Context, env uuid.UUID, w repository.Write) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return 0, f.fail
	}
	if w.Check != nil {
		list := func(kind string) ([]json.RawMessage, error) {
			out := []json.RawMessage{}
			for _, v := range f.bucket(env, kind) {
				out = append(out, v)
			}
			if f.duringCheck != nil {
				f.duringCheck()
			}
			return out, nil
		}
		if err := w.Check(list); err != nil {
			return 0, err
		}
	}
	b := f.bucket(env, w.Kind)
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
	return 1, nil
}

// bucket is where the store keeps `kind`: items for platform flows.
func (f *fakeFlowStore) bucket(env uuid.UUID, kind string) map[string]json.RawMessage {
	if env != f.env {
		panic("wrong environment")
	}
	if kind == "platform_flows" {
		return f.items
	}
	if f.others == nil {
		f.others = map[string]map[string]json.RawMessage{}
	}
	if f.others[kind] == nil {
		f.others[kind] = map[string]json.RawMessage{}
	}
	return f.others[kind]
}

func (f *fakeFlowStore) List(_ context.Context, env uuid.UUID, kind string) ([]json.RawMessage, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	out := []json.RawMessage{}
	for _, v := range f.bucket(env, kind) {
		out = append(out, v)
	}
	return out, nil
}

func (f *fakeFlowStore) Get(_ context.Context, env uuid.UUID, kind, id string) (json.RawMessage, bool, error) {
	v, ok := f.bucket(env, kind)[id]
	return v, ok, nil
}

func (f *fakeFlowStore) Put(_ context.Context, env uuid.UUID, kind, id string, value json.RawMessage) (int64, error) {
	f.bucket(env, kind)[id] = value
	return 1, nil
}

func (f *fakeFlowStore) Insert(_ context.Context, env uuid.UUID, kind, id string, value json.RawMessage) (int64, error) {
	b := f.bucket(env, kind)
	if _, ok := b[id]; ok {
		return 0, repository.ErrExists
	}
	b[id] = value
	return 1, nil
}

func (f *fakeFlowStore) Delete(_ context.Context, env uuid.UUID, kind, id string) (int64, error) {
	delete(f.bucket(env, kind), id)
	return 1, nil
}

type fakeAuditor struct {
	mu      sync.Mutex
	actions []string
	details []string // what each entry would store
}

func (a *fakeAuditor) LogSuccess(_ *gin.Context, action, _ string, _ *string, details string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.actions = append(a.actions, action)
	a.details = append(a.details, details)
}

func (a *fakeAuditor) LogError(_ *gin.Context, action, _ string, _ *string, details, errMsg string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.actions = append(a.actions, action+"!")
	a.details = append(a.details, details+" "+errMsg)
}

func flowRouter(t *testing.T) (*gin.Engine, *fakeFlowStore, *fakeAuditor) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	env := uuid.New()
	store := &fakeFlowStore{env: env, items: map[string]json.RawMessage{}}
	audit := &fakeAuditor{}
	h := NewPlatformFlowHandler(store, func(context.Context, uuid.UUID) (uuid.UUID, error) { return env, nil }, audit)
	r := gin.New()
	g := r.Group("/platform-flows")
	g.GET("", h.List)
	g.GET("/:id", h.Get)
	g.POST("", h.Create)
	g.PUT("/:id", h.Update)
	g.DELETE("/:id", h.Delete)
	return r, store, audit
}

func call(r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func TestPlatformFlowsCRUD(t *testing.T) {
	r, store, audit := flowRouter(t)

	w := call(r, "PUT", "/platform-flows/deny-internal",
		`{"name":"Deny internal","stage":"pre","uris":["/internal/*"],"plugins":{"ip-restriction":{"blacklist":["10.0.0.0/8"]}}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	var stored map[string]any
	_ = json.Unmarshal(store.items["deny-internal"], &stored)
	if stored["id"] != "deny-internal" || stored["name"] != "Deny internal" {
		t.Fatalf("stored %v", stored)
	}

	w = call(r, "POST", "/platform-flows", `{"plugins":{}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("post: %d %s", w.Code, w.Body)
	}
	var created struct{ Data map[string]any }
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if id, _ := created.Data["id"].(string); id == "" || store.items[id] == nil {
		t.Fatalf("created %v", created.Data)
	}

	w = call(r, "GET", "/platform-flows", "")
	var list struct {
		Data struct {
			List  []map[string]any `json:"list"`
			Total int              `json:"total"`
		}
	}
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if w.Code != http.StatusOK || list.Data.Total != 2 || len(list.Data.List) != 2 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}

	if w = call(r, "GET", "/platform-flows/deny-internal", ""); w.Code != http.StatusOK {
		t.Fatalf("get: %d", w.Code)
	}
	if w = call(r, "GET", "/platform-flows/nope", ""); w.Code != http.StatusNotFound {
		t.Fatalf("get missing: %d", w.Code)
	}
	if w = call(r, "DELETE", "/platform-flows/deny-internal", ""); w.Code != http.StatusOK {
		t.Fatalf("delete: %d", w.Code)
	}
	if _, ok := store.items["deny-internal"]; ok {
		t.Fatal("not deleted")
	}
	if got := strings.Join(audit.actions, ","); got != "UPDATE,CREATE,DELETE" {
		t.Fatalf("audit %s", got)
	}
}

func TestPlatformFlowsAreValidated(t *testing.T) {
	r, store, _ := flowRouter(t)
	for _, body := range []string{
		`not json`,
		`[]`,
		`{"plugins":[]}`,
		`{"stage":"middle","plugins":{}}`,
		`{"status":2,"plugins":{}}`,
		`{"uris":"/x","plugins":{}}`,
		`{"uris":["x"],"plugins":{}}`,
		`{"methods":["FETCH"],"plugins":{}}`,
		`{"priority":1.5,"plugins":{}}`,
		`{"vars":"x","plugins":{}}`,
	} {
		if w := call(r, "PUT", "/platform-flows/f", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, w.Code)
		}
	}
	if w := call(r, "PUT", "/platform-flows/bad%20id", `{"plugins":{}}`); w.Code != http.StatusBadRequest {
		t.Errorf("bad id: %d", w.Code)
	}
	if len(store.items) != 0 {
		t.Fatalf("stored %v", store.items)
	}
	// plugins defaults to none
	if w := call(r, "PUT", "/platform-flows/f", `{"vars":[["arg_a","==","1"]]}`); w.Code != http.StatusOK {
		t.Fatalf("minimal flow: %d %s", w.Code, w.Body)
	}
}

// The flows fuseone-gw cannot read would stop it from loading any later
// configuration: the console refuses them (gateway/tests/contract).
func TestPlatformFlowsFollowTheGatewayContract(t *testing.T) {
	raw, err := os.ReadFile("../../../gateway/tests/contract/platform_flows.json")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Accepted    []json.RawMessage `json:"accepted"`
		Unparseable []json.RawMessage `json:"unparseable"`
	}
	if err := json.Unmarshal(raw, &contract); err != nil {
		t.Fatal(err)
	}
	r, store, _ := flowRouter(t)
	for _, flow := range contract.Unparseable {
		if w := call(r, "PUT", "/platform-flows/f", string(flow)); w.Code != http.StatusBadRequest {
			t.Errorf("accepted %s: %d", flow, w.Code)
		}
		if w := call(r, "POST", "/platform-flows", string(flow)); w.Code != http.StatusBadRequest {
			t.Errorf("created %s: %d", flow, w.Code)
		}
	}
	if len(store.items) != 0 {
		t.Fatalf("stored %v", store.items)
	}
	for _, flow := range contract.Accepted {
		if w := call(r, "PUT", "/platform-flows/f", string(flow)); w.Code != http.StatusOK {
			t.Errorf("refused %s: %d %s", flow, w.Code, w.Body)
		}
	}
}

func TestNullPluginsAreStoredAsNone(t *testing.T) {
	r, store, _ := flowRouter(t)
	if w := call(r, "PUT", "/platform-flows/f", `{"plugins":null}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var stored map[string]any
	_ = json.Unmarshal(store.items["f"], &stored)
	if p, ok := stored["plugins"].(map[string]any); !ok || len(p) != 0 {
		t.Fatalf("stored %s", store.items["f"])
	}
}

// Creating never replaces a flow: an id in use answers 409.
func TestCreatingAFlowWithAnIDInUse(t *testing.T) {
	r, store, _ := flowRouter(t)
	if w := call(r, "POST", "/platform-flows", `{"id":"auth","name":"First"}`); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := call(r, "POST", "/platform-flows", `{"id":"auth","name":"Second"}`); w.Code != http.StatusConflict {
		t.Fatalf("second create: %d %s", w.Code, w.Body)
	}
	var stored map[string]any
	_ = json.Unmarshal(store.items["auth"], &stored)
	if stored["name"] != "First" {
		t.Fatalf("replaced: %s", store.items["auth"])
	}
	// an update still replaces
	if w := call(r, "PUT", "/platform-flows/auth", `{"name":"Edited"}`); w.Code != http.StatusOK {
		t.Fatalf("update: %d", w.Code)
	}
}

// A flow binds a WAF profile that exists: fuseone-gw answers 503 on its
// routes otherwise.
func TestAFlowBindsAnExistingWafProfile(t *testing.T) {
	r, store, _ := flowRouter(t)
	body := `{"stage":"pre","uris":["/*"],"plugins":{"waf":{"profile":"edge"}}}`
	if w := call(r, "PUT", "/platform-flows/f", body); w.Code != http.StatusBadRequest {
		t.Fatalf("missing profile: %d %s", w.Code, w.Body)
	}
	store.bucket(store.env, "waf_profiles")["edge"] = json.RawMessage(`{"id":"edge"}`)
	if w := call(r, "PUT", "/platform-flows/f", body); w.Code != http.StatusOK {
		t.Fatalf("existing profile: %d %s", w.Code, w.Body)
	}
}

// The platform's flow (request id, metrics, tracing) is the platform's:
// read, never written nor deleted here; no other flow can pass for it.
func TestThePlatformsFlowIsReadOnly(t *testing.T) {
	r, store, _ := flowRouter(t)
	store.items["fuseone_platform"] = json.RawMessage(`{"id":"fuseone_platform","system":true,"plugins":{"request-id":{}}}`)
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/platform-flows/fuseone_platform", `{"plugins":{}}`},
		{"DELETE", "/platform-flows/fuseone_platform", ``},
		{"POST", "/platform-flows", `{"id":"fuseone_platform","plugins":{}}`},
	} {
		if w := call(r, c.method, c.path, c.body); w.Code != http.StatusForbidden {
			t.Errorf("%s %s: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
	if w := call(r, "GET", "/platform-flows/fuseone_platform", ""); w.Code != http.StatusOK {
		t.Fatalf("get: %d", w.Code)
	}
	if !strings.Contains(string(store.items["fuseone_platform"]), "request-id") {
		t.Fatal("the platform's flow changed")
	}
	if w := call(r, "PUT", "/platform-flows/mine", `{"system":true,"plugins":{}}`); w.Code != http.StatusOK {
		t.Fatalf("put: %d", w.Code)
	}
	if strings.Contains(string(store.items["mine"]), "system") {
		t.Fatalf("a flow made itself a system one: %s", store.items["mine"])
	}
}
