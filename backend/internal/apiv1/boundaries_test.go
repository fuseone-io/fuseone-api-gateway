// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/testdb"
)

// Preserve the difference between no header, one empty value and several.
func send(x *exchange, method, path, bearer, body string, environments ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, base+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, env := range environments {
		req.Header.Add("X-Environment-ID", env)
	}
	w := httptest.NewRecorder()
	x.r.ServeHTTP(w, req)
	return w
}

func TestAnExplicitEnvironmentNeverDefaults(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("automation", "routes:read", "routes:write")
	other := testdb.Env(t, x.pool, "secondary").String()
	const path = "/gateway/routes/environment-test"
	for _, tc := range []struct {
		label  string
		values []string
	}{
		{"empty", []string{""}},
		{"empty first", []string{"", other}},
		{"two targets", []string{x.env.String(), other}},
		{"two identical values", []string{other, other}},
		{"not in UUID format", []string{strings.ReplaceAll(other, "-", "")}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			w := send(x, "PUT", path, session, `{"uri":"/example"}`, tc.values...)
			if w.Code != 400 || !strings.Contains(w.Body.String(), "INVALID_ENVIRONMENT") {
				t.Errorf("ambiguous or invalid target: got %d, want 400 INVALID_ENVIRONMENT", w.Code)
			}
			for _, id := range []string{x.env.String(), other} {
				if got := send(x, "GET", path, session, "", id).Code; got != 404 {
					t.Errorf("unexpected resource in %s: GET returned %d", id, got)
					send(x, "DELETE", path, session, "", id)
				}
			}
		})
	}
	x.call("PUT", path, session, "", `{"uri":"/default"}`, 200)
	x.call("GET", path, session, x.env.String(), nil, 200)
	x.call("GET", path, session, other, nil, 404)
	x.call("PUT", path, session, other, `{"uri":"/secondary"}`, 200)
	if w := send(x, "GET", path, session, ""); !strings.Contains(w.Body.String(), "/default") {
		t.Error("the explicit write changed the default")
	}
}

func TestDefinitionWritesRespectTheContract(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("author", "apis:read", "apis:write")
	valid := `{"name":"original","definition":{"flows":[]}}`
	created := x.call("POST", "/apis", session, "", valid, 201).data(t)
	path := "/apis/" + created["id"].(string)
	for _, tc := range []struct{ name, body string }{
		{"missing name", `{"definition":{}}`},
		{"empty name", `{"name":"","definition":{}}`},
		{"null description", `{"name":"changed","description":null,"definition":{}}`},
		{"wrong case", `{"Name":"changed","definition":{}}`},
		{"array", `{"name":"changed","definition":[]}`},
		{"null", `{"name":"changed","definition":null}`},
		{"scalar", `{"name":"changed","definition":42}`},
		{"two objects", valid + " {}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, op := range []struct{ method, url string }{{"POST", "/apis"}, {"PUT", path}} {
				w := send(x, op.method, op.url, session, tc.body)
				if w.Code != 400 {
					t.Errorf("%s returned %d, want 400", op.method, w.Code)
				}
			}
		})
	}
	var page struct {
		Data []struct {
			Name       string
			Definition json.RawMessage
		}
	}
	w := send(x, "GET", "/apis", session, "")
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Data) != 1 || page.Data[0].Name != "original" ||
		!strings.Contains(string(page.Data[0].Definition), "flows") {
		t.Error("invalid input changed the stored definitions")
	}
}

func TestDefinitionQueryIsValidatedBeforeListing(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("reader", "apis:read")
	for _, query := range []string{"page=0", "page=1&page=2", "page=abc", "page_size=-1", "page_size=101",
		"page=9223372036854775807&page_size=100", "api_group_id=bad", "api_group_id="} {
		w := send(x, "GET", "/apis?"+query, session, "")
		if w.Code != 400 {
			t.Errorf("%s: got %d, want 400", query, w.Code)
		}
	}
	x.call("GET", "/apis?page_size=100&page=2&api_group_id="+uuid.NewString(), session, "", nil, 200)
}

func TestGatewayResourceIDsRoundTrip(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("writer", "routes:read", "routes:write")
	const collection = "/gateway/routes"
	const id = "report#2026"
	path := collection + "/" + url.PathEscape(id)
	x.call("PUT", collection+"/report", session, "", `{"uri":"/original"}`, 200)
	check := func(method, path string, body any, want int) {
		t.Helper()
		row := x.call(method, path, session, "", body, want).data(t)
		value, _ := row["value"].(map[string]any)
		if value["id"] != id {
			t.Errorf("%s addressed %v instead of %s", method, value["id"], id)
		}
	}
	check("POST", collection, map[string]string{"id": id, "uri": "/one"}, 201)
	check("GET", path, nil, 200)
	check("PUT", path, `{"uri":"/two"}`, 200)
	check("PATCH", path, `{"desc":"patched"}`, 200)
	x.call("DELETE", path, session, "", nil, 200)
	w := send(x, "GET", collection+"/report", session, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "/original") {
		t.Errorf("the other resource changed or disappeared (GET %d)", w.Code)
	}
}

func TestGatewayIDsFitOnePathSegment(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("author", "routes:write", "consumers:write", "consumers:read")
	x.call("POST", "/gateway/routes", session, "", `{"id":"nested/route","uri":"/example"}`, 400)
	x.call("POST", "/gateway/consumers", session, "", `{"username":"nested/name"}`, 400)
	x.call("POST", "/gateway/consumers", session, "", `{"username":"reader?50%"}`, 201)
	x.call("GET", "/gateway/consumers/"+url.PathEscape("reader?50%"), session, "", nil, 200)
}

func TestTheDeclaredPermissionAloneReachesEachOperation(t *testing.T) {
	x := newExchange(t)
	for _, op := range x.s.operations() {
		permission, _ := op.Op["x-fuseone-permission"].(string)
		if permission == "" {
			continue
		}
		// Missing targets and non-object bodies keep this a read-only probe.
		path := strings.TrimPrefix(concrete(op.Path), base)
		// A person in the database, as the writes that check the
		// grantor's current role need.
		_, session := x.user("probe", permission)
		w := send(x, op.Method, path, session, "[]")
		switch w.Code {
		case http.StatusOK, http.StatusBadRequest, http.StatusNotFound:
		default:
			t.Errorf("%s with %s alone returned %d", op.key(), permission, w.Code)
		}
	}
}

func TestContractDescribesEnvironmentChecksAndTokenCaching(t *testing.T) {
	s := loadSpec(t)
	var missing []string
	for _, op := range s.operations() {
		if op.Op["x-fuseone-access"] == "public" {
			continue
		}
		_, bad := s.response(op, 400)
		_, unknown := s.response(op, 404)
		item := obj(obj(s.doc["paths"])[strings.TrimPrefix(op.Path, base)])
		declared := false
		for _, p := range asList(item["parameters"]) {
			if obj(p)["$ref"] == "#/components/parameters/EnvironmentHeader" {
				declared = true
			}
		}
		if !declared || !bad || !unknown {
			missing = append(missing, op.key())
		}
	}
	if len(missing) > 0 {
		t.Errorf("environment header or 400/404 missing on %v", missing)
	}
	for _, method := range []string{"POST", "PUT"} {
		path := base + "/gateway/consumers"
		if method == "PUT" {
			path += "/example"
		}
		op, _ := s.match(method, path)
		ref, ok := jsonRef(obj(op.Op["requestBody"]))
		if !ok || s.fits(t, ref, []byte(`{}`)) == nil {
			t.Errorf("%s must require a username", op.key())
		}
	}
	op, _ := s.match("POST", base+"/api-tokens")
	created, _ := s.response(op, 201)
	if obj(obj(obj(created["headers"])["Cache-Control"])["schema"])["const"] != "no-store" {
		t.Error("token response does not declare Cache-Control: no-store")
	}
}

func TestInvalidDeploymentShapeIsAClientError(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("author", "apis:read", "apis:write")
	// A draft is an object. Some fields are only read when it is deployed.
	for _, definition := range []string{`{"flows":"invalid"}`, `{"flows":[{"policies":{}}]}`, `{"labels":"invalid"}`} {
		row := x.call("POST", "/apis", session, "", map[string]any{"name": "draft", "definition": json.RawMessage(definition)}, 201).data(t)
		path := "/apis/" + row["id"].(string)
		w := x.call("POST", path+"/deploy", session, "", nil, 422)
		if !strings.Contains(string(w.body), "INVALID_DEFINITION") || strings.Contains(string(w.body), "unmarshal") {
			t.Error("want a stable error about the draft")
		}
		if err := json.Unmarshal(x.call("GET", path+"/deployments", session, "", nil, 200).body, &row); err != nil || len(asList(row["data"])) != 0 {
			t.Error("a refused draft should have no deployments")
		}
	}
}

func TestTokenCreationRequiresAContractBody(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("issuer", "routes:read")
	for _, tc := range []struct{ name, extra string }{
		{"two objects", "} {"},
		{"null owner", `,"owner_id":null`},
		{"null description", `,"description":null`},
		{"raw description too long", `,"description":"` + strings.Repeat("a", 500) + ` "`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"name":"pipeline","permissions":["routes:read"],"expires_at":"` + time.Now().UTC().Add(time.Hour).Format(time.RFC3339) + `"` + tc.extra + "}"
			if w := send(x, "POST", "/api-tokens", session, body); w.Code != 400 {
				t.Errorf("unexpected status %d, want 400", w.Code)
			}
		})
	}
	var rows struct{ Data []json.RawMessage }
	if err := json.Unmarshal(x.call("GET", "/api-tokens", session, "", nil, 200).body, &rows); err != nil || len(rows.Data) != 0 {
		t.Error("invalid token requests must not issue credentials")
	}
}
