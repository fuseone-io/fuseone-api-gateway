// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func wafRouter(t *testing.T) (*gin.Engine, *fakeFlowStore, *fakeAuditor) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	env := uuid.New()
	store := &fakeFlowStore{env: env, items: map[string]json.RawMessage{}}
	audit := &fakeAuditor{}
	h := NewWafProfileHandler(store, func(context.Context, uuid.UUID) (uuid.UUID, error) { return env, nil }, audit)
	r := gin.New()
	g := r.Group("/waf-profiles")
	g.GET("", h.List)
	g.GET("/:id", h.Get)
	g.POST("", h.Create)
	g.PUT("/:id", h.Update)
	g.DELETE("/:id", h.Delete)
	return r, store, audit
}

func TestWafProfilesCRUD(t *testing.T) {
	r, store, audit := wafRouter(t)
	w := call(r, "PUT", "/waf-profiles/public",
		`{"name":"Public","mode":"block","exclude":[933],"routes":["orders"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	var stored map[string]any
	_ = json.Unmarshal(store.bucket(store.env, "waf_profiles")["public"], &stored)
	if stored["id"] != "public" || stored["mode"] != "block" {
		t.Fatalf("stored %v", stored)
	}
	if w := call(r, "POST", "/waf-profiles", `{"id":"public"}`); w.Code != http.StatusConflict {
		t.Fatalf("create over an id in use: %d", w.Code)
	}
	if w := call(r, "POST", "/waf-profiles", `{"name":"Watch"}`); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	w = call(r, "GET", "/waf-profiles", "")
	var listed struct {
		Data struct{ Total int }
	}
	_ = json.Unmarshal(w.Body.Bytes(), &listed)
	if w.Code != http.StatusOK || listed.Data.Total != 2 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if w := call(r, "GET", "/waf-profiles/nope", ""); w.Code != http.StatusNotFound {
		t.Fatalf("get missing: %d", w.Code)
	}
	if w := call(r, "DELETE", "/waf-profiles/public", ""); w.Code != http.StatusOK {
		t.Fatalf("delete: %d", w.Code)
	}
	if got := audit.actions; len(got) != 3 || got[0] != "UPDATE" || got[1] != "CREATE" || got[2] != "DELETE" {
		t.Fatalf("audit %v", got)
	}
}

// A route or service belongs to one profile: fuseone-gw would not serve a
// route two profiles name.
func TestAWafProfileCannotNameARouteAnotherNames(t *testing.T) {
	r, _, _ := wafRouter(t)
	if w := call(r, "PUT", "/waf-profiles/a", `{"routes":["r1"],"services":["s1"]}`); w.Code != http.StatusOK {
		t.Fatalf("a: %d %s", w.Code, w.Body)
	}
	for _, body := range []string{`{"routes":["r2","r1"]}`, `{"services":["s1"]}`} {
		w := call(r, "PUT", "/waf-profiles/b", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	// a profile may keep naming its own
	if w := call(r, "PUT", "/waf-profiles/a", `{"routes":["r1","r3"]}`); w.Code != http.StatusOK {
		t.Fatalf("a again: %d %s", w.Code, w.Body)
	}
	if w := call(r, "PUT", "/waf-profiles/c", `{"routes":["r4","r4"]}`); w.Code != http.StatusBadRequest {
		t.Fatalf("named twice: %d", w.Code)
	}
}

// Deleting a profile a platform flow binds would leave the flow's routes
// unserved: it is refused until the flow lets go of it.
func TestAWafProfileAFlowBindsIsNotDeleted(t *testing.T) {
	r, store, _ := wafRouter(t)
	if w := call(r, "PUT", "/waf-profiles/edge", `{}`); w.Code != http.StatusOK {
		t.Fatalf("put: %d", w.Code)
	}
	store.items["f"] = json.RawMessage(`{"id":"f","plugins":{"waf":{"profile":"edge"}}}`)
	if w := call(r, "DELETE", "/waf-profiles/edge", ""); w.Code != http.StatusConflict {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	store.items["f"] = json.RawMessage(`{"id":"f","plugins":{}}`)
	if w := call(r, "DELETE", "/waf-profiles/edge", ""); w.Code != http.StatusOK {
		t.Fatalf("delete after: %d %s", w.Code, w.Body)
	}
}

// The profiles fuseone-gw cannot read would stop it from loading any later
// configuration, and those it cannot compile would leave their routes
// unserved: the console refuses both (gateway/tests/contract).
func TestWafProfilesFollowTheGatewayContract(t *testing.T) {
	raw, err := os.ReadFile("../../../gateway/tests/contract/waf_profiles.json")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Accepted    []json.RawMessage `json:"accepted"`
		Unparseable []json.RawMessage `json:"unparseable"`
		Invalid     []json.RawMessage `json:"invalid"`
	}
	if err := json.Unmarshal(raw, &contract); err != nil {
		t.Fatal(err)
	}
	r, store, _ := wafRouter(t)
	for _, p := range append(contract.Unparseable, contract.Invalid...) {
		if w := call(r, "PUT", "/waf-profiles/p", string(p)); w.Code != http.StatusBadRequest {
			t.Errorf("accepted %s: %d", p, w.Code)
		}
	}
	if n := len(store.bucket(store.env, "waf_profiles")); n != 0 {
		t.Fatalf("stored %d", n)
	}
	for _, p := range contract.Accepted {
		if w := call(r, "PUT", "/waf-profiles/p", string(p)); w.Code != http.StatusOK {
			t.Errorf("refused %s: %d %s", p, w.Code, w.Body)
		}
	}
}

// Two edits that name the same route cannot both pass: the check is made
// with the write, under the store's lock (repository.Write). The second
// edit comes while the first is being checked.
func TestTwoProfilesCannotTakeTheSameRouteAtOnce(t *testing.T) {
	r, store, _ := wafRouter(t)
	second := make(chan int)
	store.duringCheck = func() {
		store.duringCheck = nil
		go func() { second <- call(r, "PUT", "/waf-profiles/b", `{"routes":["orders"]}`).Code }()
		time.Sleep(20 * time.Millisecond)
	}
	first := call(r, "PUT", "/waf-profiles/a", `{"routes":["orders"]}`).Code
	if s := <-second; first != http.StatusOK || s != http.StatusBadRequest {
		t.Fatalf("first edit %d, second %d: want 200 then 400", first, s)
	}
	if n := len(store.bucket(store.env, "waf_profiles")); n != 1 {
		t.Fatalf("profiles: %d", n)
	}
}

// A store that fails is the service's fault, not the form's.
func TestAStoreFailureIsNotAValidationError(t *testing.T) {
	r, store, _ := wafRouter(t)
	store.fail = errors.New("connection refused")
	if w := call(r, "PUT", "/waf-profiles/a", `{"routes":["orders"]}`); w.Code != http.StatusInternalServerError {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	if w := call(r, "DELETE", "/waf-profiles/a", ""); w.Code != http.StatusInternalServerError {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
}
