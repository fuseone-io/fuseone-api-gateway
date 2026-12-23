// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/service"
)

// Bodies the console sends, each with secrets marked SECRET.
var sensitiveBodies = map[string]string{
	"ssls": `{"id":"api","snis":["api.example.com"],"cert":"-----BEGIN CERTIFICATE-----SECRET-cert",` +
		`"key":"-----BEGIN PRIVATE KEY-----SECRET-key","certs":["SECRET-c2"],"keys":["SECRET-k2"]}`,
	"consumers": `{"username":"alice","desc":"SECRET-free-text","plugins":{"key-auth":{"key":"SECRET-apikey"},` +
		`"basic-auth":{"username":"alice","password":"SECRET-pass"},"jwt-auth":{"key":"k","secret":"SECRET-jwt"}}}`,
	"secrets": `{"uri":"https://vault.example.com","prefix":"kv","token":"SECRET-vault"}`,
	"routes": `{"id":"r1","name":"Orders","uris":["/orders/*"],"methods":["GET"],"hosts":["api.example.com"],` +
		`"plugins":{"openid-connect":{"client_id":"c","client_secret":"SECRET-oidc"}},` +
		`"upstream":{"nodes":{"backend:80":1},"tls":{"client_key":"SECRET-mtls"}}}`,
	"upstreams": `{"id":"u1","name":"Backend","nodes":[{"host":"b","port":80,"weight":1}],` +
		`"tls":{"client_cert":"C","client_key":"SECRET-upstream-key"},"labels":{"team":"SECRET-label"}}`,
	"platform_flows": `{"id":"auth","name":"Auth","stage":"pre","priority":10,` +
		`"plugins":{"key-auth":{},"limit-count":{"redis_password":"SECRET-redis"}}}`,
}

func TestAuditSummaryLeavesValuesOut(t *testing.T) {
	for kind, body := range sensitiveBodies {
		got := auditSummary([]byte(body))
		if strings.Contains(got, "SECRET") {
			t.Errorf("%s: summary keeps a secret: %s", kind, got)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(got), &v); err != nil {
			t.Errorf("%s: summary is not a JSON object: %s", kind, got)
		}
		if _, ok := v["fields"]; !ok {
			t.Errorf("%s: summary does not say which fields were sent: %s", kind, got)
		}
	}
}

func TestAuditSummaryTellsWhatChanged(t *testing.T) {
	var ssl, consumer, route map[string]any
	_ = json.Unmarshal([]byte(auditSummary([]byte(sensitiveBodies["ssls"]))), &ssl)
	_ = json.Unmarshal([]byte(auditSummary([]byte(sensitiveBodies["consumers"]))), &consumer)
	_ = json.Unmarshal([]byte(auditSummary([]byte(sensitiveBodies["routes"]))), &route)

	if ssl["id"] != "api" || !sameStrings(ssl["snis"], "api.example.com") ||
		!sameStrings(ssl["fields"], "cert", "certs", "id", "key", "keys", "snis") {
		t.Errorf("ssl summary %v", ssl)
	}
	if consumer["username"] != "alice" ||
		!sameStrings(consumer["plugins"], "basic-auth", "jwt-auth", "key-auth") {
		t.Errorf("consumer summary %v", consumer)
	}
	if route["name"] != "Orders" || !sameStrings(route["uris"], "/orders/*") ||
		!sameStrings(route["methods"], "GET") || !sameStrings(route["plugins"], "openid-connect") {
		t.Errorf("route summary %v", route)
	}
}

func TestAuditSummaryOfSomethingElse(t *testing.T) {
	for _, body := range []string{"", "not json", `[1,2]`, `"text"`} {
		if got := auditSummary([]byte(body)); got != "{}" {
			t.Errorf("auditSummary(%q) = %s, want {}", body, got)
		}
	}
}

func sameStrings(v any, want ...string) bool {
	list, ok := v.([]any)
	if !ok || len(list) != len(want) {
		return false
	}
	for i, w := range want {
		if list[i] != w {
			return false
		}
	}
	return true
}

// The generic handler records what an operator changed, never the values.
func TestGatewayResourceAuditKeepsNoSecrets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(r.URL.Path, "/fail") {
			w.WriteHeader(http.StatusBadRequest)
			// an error that repeats what it was sent
			_, _ = w.Write([]byte(`{"error_msg":"invalid key SECRET-echoed"}`))
			return
		}
		_, _ = w.Write([]byte(`{"key":"/apisix/x","value":` + string(body) + `}`))
	}))
	t.Cleanup(admin.Close)
	registry := fallbackRegistry(&config.APISIXConfig{AdminURL: admin.URL})

	for kind, body := range sensitiveBodies {
		if kind == "platform_flows" {
			continue
		}
		audit := &fakeAuditor{}
		h := NewAPISIXResourceHandler(registry, audit, kind)
		r := gin.New()
		r.POST("/r", h.Create)
		r.PUT("/r/:id", h.Update)
		r.PATCH("/r/:id", h.Patch)
		call(r, "POST", "/r", body)
		call(r, "PUT", "/r/x", body)
		call(r, "PATCH", "/r/x", body)
		call(r, "PUT", "/r/fail", body)
		if len(audit.details) != 4 {
			t.Fatalf("%s: %d audit entries", kind, len(audit.details))
		}
		for _, d := range audit.details {
			if strings.Contains(d, "SECRET") {
				t.Errorf("%s: audit keeps a secret: %s", kind, d)
			}
		}
	}
}

func TestPlatformFlowAuditKeepsNoSecrets(t *testing.T) {
	r, _, audit := flowRouter(t)
	if w := call(r, "POST", "/platform-flows", sensitiveBodies["platform_flows"]); w.Code != http.StatusCreated {
		t.Fatalf("create: got HTTP %d, want 201", w.Code)
	}
	if w := call(r, "PUT", "/platform-flows/auth", sensitiveBodies["platform_flows"]); w.Code != http.StatusOK {
		t.Fatalf("update: got HTTP %d, want 200", w.Code)
	}
	if len(audit.details) != 2 {
		t.Fatalf("audit entries %v", audit.actions)
	}
	for _, d := range audit.details {
		if strings.Contains(d, "SECRET") {
			t.Errorf("audit keeps a secret: %s", d)
		}
	}
}

func TestAuditErrorKeepsOnlyWhatHappened(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&service.GatewayError{Status: 400, Message: "invalid key SECRET-echoed"}, "gateway refused the request (HTTP 400)"},
		{fmt.Errorf("creating routes: %w", &service.GatewayError{Status: 409, Message: "SECRET"}), "gateway refused the request (HTTP 409)"},
		{errors.New("dial tcp: SECRET-host"), "request failed"},
	}
	for _, tc := range cases {
		if got := auditError(tc.err); got != tc.want {
			t.Errorf("auditError(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestSecretManagerAuditUsesGatewayStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error_msg":"fixture-validation-message"}`))
	}))
	t.Cleanup(admin.Close)
	audit := &fakeAuditor{}
	h := NewGatewaySecretManagerHandler(fallbackRegistry(&config.APISIXConfig{AdminURL: admin.URL}), audit)
	r := gin.New()
	r.PUT("/secret-managers/:type/:name", h.Save)
	r.DELETE("/secret-managers/:type/:name", h.Delete)

	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		body := ""
		if method == http.MethodPut {
			body = `{"config":{"uri":"https://vault.example.com","prefix":"kv","token":"$env://FIXTURE"}}`
		}
		w := call(r, method, "/secret-managers/vault/example", body)
		if w.Code != http.StatusBadGateway || (method == http.MethodPut && !strings.Contains(w.Body.String(), "fixture-validation-message")) {
			t.Fatalf("%s should return the gateway error to the caller, got HTTP %d", method, w.Code)
		}
	}
	if len(audit.details) != 2 {
		t.Fatalf("got %d audit events, want 2", len(audit.details))
	}
	for i, entry := range audit.details {
		safe := strings.HasSuffix(entry, "gateway refused the request (HTTP 400)")
		if audit.actions[i] == "DELETE!" {
			// Delete can return a generic error without a gateway status.
			safe = safe || strings.HasSuffix(entry, "request failed")
		}
		if strings.Contains(entry, "fixture-validation-message") || !safe {
			t.Errorf("unexpected audit error summary for %s", audit.actions[i])
		}
	}
}
