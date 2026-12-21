package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/config"
)

// Bodies the console sends, each with secrets marked SECRET.
var sensitiveBodies = map[string]string{
	"ssls": `{"id":"api","snis":["api.example.com"],"cert":"-----BEGIN CERTIFICATE-----SECRET-cert",` +
		`"key":"-----BEGIN PRIVATE KEY-----SECRET-key","certs":["SECRET-c2"],"keys":["SECRET-k2"]}`,
	"consumers": `{"username":"alice","desc":"Alice","plugins":{"key-auth":{"key":"SECRET-apikey"},` +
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
	if consumer["username"] != "alice" || consumer["desc"] != "Alice" ||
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
			_, _ = w.Write([]byte(`{"error_msg":"invalid configuration"}`))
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
	call(r, "PUT", "/platform-flows/auth", sensitiveBodies["platform_flows"])
	call(r, "POST", "/platform-flows", sensitiveBodies["platform_flows"])
	if len(audit.details) != 2 {
		t.Fatalf("audit entries %v", audit.actions)
	}
	for _, d := range audit.details {
		if strings.Contains(d, "SECRET") {
			t.Errorf("audit keeps a secret: %s", d)
		}
	}
}
