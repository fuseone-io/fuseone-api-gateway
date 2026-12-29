// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
)

func (f *eventEnvHTTP) plugins(t *testing.T) map[string]any {
	t.Helper()
	w := f.do(t, "GET", "/event-apis/"+f.id.String(), uuid.Nil, nil)
	var body struct {
		Data model.EventApi `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(body.Data.Plugins, &out); err != nil {
		t.Fatalf("plugins %s: %v", body.Data.Plugins, err)
	}
	return out
}

// The Event API's policies are an object of plugin configurations, saved
// as given; an update without them keeps them.
func TestEventAPIPoliciesAreSaved(t *testing.T) {
	f := newEventEnvHTTP(t)
	policies := map[string]any{
		"key-auth":    map[string]any{"hide_credentials": true},
		"limit-count": map[string]any{"count": 100, "time_window": 60, "key": "consumer_name"},
	}
	if w := f.do(t, "PUT", "/event-apis/"+f.id.String(), uuid.Nil, map[string]any{"plugins": policies}); w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	got := f.plugins(t)
	if len(got) != 2 || got["key-auth"].(map[string]any)["hide_credentials"] != true {
		t.Fatalf("plugins %v", got)
	}
	if w := f.do(t, "PUT", "/event-apis/"+f.id.String(), uuid.Nil, map[string]any{"description": "d"}); w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	if got := f.plugins(t); len(got) != 2 {
		t.Fatalf("an update without plugins changed them: %v", got)
	}
	// An empty object removes them all.
	if w := f.do(t, "PUT", "/event-apis/"+f.id.String(), uuid.Nil, map[string]any{"plugins": map[string]any{}}); w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	if got := f.plugins(t); len(got) != 0 {
		t.Fatalf("plugins %v", got)
	}
}

// What is not an object of objects is refused before it is stored, and
// so is proxy-rewrite: the routes set their own, which maps the path to
// the Event Gateway and adds its key.
func TestEventAPIPoliciesAreChecked(t *testing.T) {
	f := newEventEnvHTTP(t)
	for name, body := range map[string]string{
		"array":         `{"plugins": [{"key-auth": {}}]}`,
		"string":        `{"plugins": "key-auth"}`,
		"null":          `{"plugins": null}`,
		"config number": `{"plugins": {"key-auth": 1}}`,
		"config null":   `{"plugins": {"key-auth": null}}`,
		"empty name":    `{"plugins": {"": {}}}`,
		"proxy-rewrite": `{"plugins": {"proxy-rewrite": {"uri": "/elsewhere"}}}`,
		"legacy field":  `{"apisix_plugins": {"proxy-rewrite": {}}}`,
	} {
		w := f.do(t, "PUT", "/event-apis/"+f.id.String(), uuid.Nil, json.RawMessage(body))
		if w.Code != http.StatusBadRequest || errorCode(t, w) != "INVALID_PLUGINS" {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		create := json.RawMessage(strings.Replace(body, "{", `{"name":"N","slug":"n-`+strings.ReplaceAll(name, " ", "-")+`","topic_name":"t","kafka_connection_id":"`+f.conn.String()+`",`, 1))
		w = f.do(t, "POST", "/event-apis", uuid.Nil, create)
		if w.Code != http.StatusBadRequest || errorCode(t, w) != "INVALID_PLUGINS" {
			t.Errorf("create, %s: %d %s", name, w.Code, w.Body)
		}
	}
	if w := f.do(t, "PUT", "/event-apis/"+f.id.String(), uuid.Nil, json.RawMessage(`{"plugins": {"proxy-rewrite": {}}}`)); !strings.Contains(w.Body.String(), "proxy-rewrite") {
		t.Fatalf("the answer does not name the plugin: %s", w.Body)
	}
}

// A deployment built from other settings than the Event API's current ones
// is outdated until it is deployed again.
func TestEventAPIDeploymentOutdated(t *testing.T) {
	f := newEventEnvHTTP(t)
	if w := f.do(t, "POST", "/event-apis/"+f.id.String()+"/deploy", f.src, nil); w.Code != http.StatusOK {
		t.Fatalf("deploy: %d %s", w.Code, w.Body)
	}
	if d := f.deployments(t); len(d) != 1 || d[0].Outdated {
		t.Fatalf("after deploy %+v", d)
	}
	// The update answers with the flags of the settings it saved.
	update := func(body string) []model.EventApiDeployment {
		t.Helper()
		w := f.do(t, "PUT", "/event-apis/"+f.id.String(), uuid.Nil, json.RawMessage(body))
		if w.Code != http.StatusOK {
			t.Fatalf("update: %d %s", w.Code, w.Body)
		}
		var resp struct{ Data model.EventApi }
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Data.Deployments
	}
	// Saving the settings it was deployed with leaves it current.
	if d := update(`{"plugins": {}}`); len(d) != 1 || d[0].Outdated {
		t.Fatalf("update answered %+v", d)
	}
	if d := f.deployments(t); d[0].Outdated {
		t.Fatal("the same settings made the deployment outdated")
	}
	if d := update(`{"plugins": {"key-auth": {"hide_credentials": true}}}`); len(d) != 1 || !d[0].Outdated {
		t.Fatalf("update answered %+v", d)
	}
	if d := f.deployments(t); !d[0].Outdated {
		t.Fatal("new plugins left the deployment current")
	}
	// And back: the deployment is current again.
	if d := update(`{"plugins": {}}`); d[0].Outdated {
		t.Fatal("the update answered a stale flag")
	}
	if w := f.do(t, "POST", "/event-apis/"+f.id.String()+"/deploy", f.src, nil); w.Code != http.StatusOK {
		t.Fatalf("redeploy: %d %s", w.Code, w.Body)
	}
	if d := f.deployments(t); d[0].Outdated {
		t.Fatal("still outdated after the redeploy")
	}
}
