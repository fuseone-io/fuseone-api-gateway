// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func listRouter(t *testing.T) (*gin.Engine, *fakeFlowStore) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	env := uuid.New()
	store := &fakeFlowStore{env: env, items: map[string]json.RawMessage{}}
	h := NewListHandler(store, func(context.Context, uuid.UUID) (uuid.UUID, error) { return env, nil }, &fakeAuditor{})
	r := gin.New()
	g := r.Group("/lists")
	g.GET("", h.List)
	g.GET("/:id", h.Get)
	g.POST("", h.Create)
	g.PUT("/:id", h.Update)
	g.DELETE("/:id", h.Delete)
	return r, store
}

// The console accepts the lists fuseone-gw can use, and no other
// (gateway/tests/contract/lists.json).
func TestListsFollowTheGatewayContract(t *testing.T) {
	raw, err := os.ReadFile("../../../gateway/tests/contract/lists.json")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Accepted    []json.RawMessage `json:"accepted"`
		Unparseable []json.RawMessage `json:"unparseable"`
		Unusable    []json.RawMessage `json:"unusable"`
	}
	if err := json.Unmarshal(raw, &contract); err != nil {
		t.Fatal(err)
	}
	r, store := listRouter(t)
	for _, l := range append(contract.Unparseable, contract.Unusable...) {
		if w := call(r, "PUT", "/lists/l", string(l)); w.Code != http.StatusBadRequest {
			t.Errorf("accepted %s: %d", l, w.Code)
		}
	}
	if n := len(store.bucket(store.env, "lists")); n != 0 {
		t.Fatalf("stored %d", n)
	}
	for _, l := range contract.Accepted {
		if w := call(r, "PUT", "/lists/l", string(l)); w.Code != http.StatusOK {
			t.Errorf("refused %s: %d %s", l, w.Code, w.Body)
		}
	}
}

func TestListsAreStoredTrimmedWithTheirComments(t *testing.T) {
	r, store := listRouter(t)
	w := call(r, "PUT", "/lists/offices",
		`{"name":"Offices","kind":"ip","items":[{"value":" 10.1.0.0/16 ","comment":"Recife"},{"value":"192.0.2.7"}],"extra":1}`)
	if w.Code != http.StatusOK {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	var got map[string]any
	_ = json.Unmarshal(store.bucket(store.env, "lists")["offices"], &got)
	items := got["items"].([]any)
	if got["id"] != "offices" || got["kind"] != "ip" || len(items) != 2 ||
		items[0].(map[string]any)["value"] != "10.1.0.0/16" || items[0].(map[string]any)["comment"] != "Recife" {
		t.Fatalf("stored %v", got)
	}
	if _, has := got["extra"]; has {
		t.Fatalf("kept an unknown field: %v", got)
	}
	if w := call(r, "PUT", "/lists/bad%21id", `{"kind":"ip","items":[]}`); w.Code != http.StatusBadRequest {
		t.Fatalf("bad id: %d", w.Code)
	}
}

// A list still referenced cannot be deleted: its policies would be refused.
func TestAListInUseIsNotDeleted(t *testing.T) {
	r, store := listRouter(t)
	if w := call(r, "PUT", "/lists/offices", `{"kind":"ip","items":[{"value":"10.0.0.1"}]}`); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	store.bucket(store.env, "routes")["r1"] = json.RawMessage(
		`{"id":"r1","plugins":{"ip-restriction":{"whitelist":["$list://offices"]}}}`)
	w := call(r, "DELETE", "/lists/offices", "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "route r1") {
		t.Fatalf("delete in use: %d %s", w.Code, w.Body)
	}
	// a longer id that starts the same is another list
	delete(store.bucket(store.env, "routes"), "r1")
	store.bucket(store.env, "platform_flows")["f"] = json.RawMessage(
		`{"id":"f","plugins":{"ip-restriction":{"whitelist":["$list://offices-2"]}}}`)
	if w := call(r, "DELETE", "/lists/offices", ""); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
}

func TestAFlowNamingAMissingListIsRefused(t *testing.T) {
	r, store, _ := flowRouter(t)
	flow := `{"phase":"pre","plugins":{"ip-restriction":{"whitelist":["$list://offices"]}}}`
	if w := call(r, "PUT", "/platform-flows/f", flow); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "list offices") {
		t.Fatalf("missing list: %d %s", w.Code, w.Body)
	}
	store.bucket(store.env, "lists")["offices"] = json.RawMessage(`{"id":"offices","kind":"ip","items":[]}`)
	if w := call(r, "PUT", "/platform-flows/f", flow); w.Code != http.StatusOK {
		t.Fatalf("with the list: %d %s", w.Code, w.Body)
	}
}
