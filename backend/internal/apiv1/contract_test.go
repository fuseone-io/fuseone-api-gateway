// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/api/openapi"
	"github.com/fuseone/api-gateway/internal/apiv1"
	"github.com/fuseone/api-gateway/internal/middleware"
)

const contractSecret = "contract-test-secret-0123456789abcdef"

// The access an operation documents: a permission, or one of these.
var accesses = []string{"public", "authenticated", "session"}

func TestTheContractIsWellFormed(t *testing.T) {
	s := loadSpec(t)
	if v, _ := s.doc["openapi"].(string); !strings.HasPrefix(v, "3.1.") {
		t.Fatalf("openapi %q, want 3.1.x: its schemas are JSON Schema 2020-12", v)
	}
	if v, _ := obj(s.doc["info"])["version"].(string); !regexp.MustCompile(`^1\.\d+\.\d+$`).MatchString(v) {
		t.Errorf("info.version %q, want 1.x.y", v)
	}
	servers, _ := s.doc["servers"].([]any)
	if len(servers) != 1 || obj(servers[0])["url"] != base {
		t.Errorf("servers %v, want only %s", servers, base)
	}
	bearer := obj(obj(obj(s.doc["components"])["securitySchemes"])["bearer"])
	if bearer["type"] != "http" || bearer["scheme"] != "bearer" {
		t.Errorf("components.securitySchemes.bearer %v, want http bearer", bearer)
	}
	global, _ := s.doc["security"].([]any)
	if len(global) != 1 || obj(global[0])["bearer"] == nil {
		t.Errorf("security %v, want bearer for every operation by default", global)
	}
	if strings.Contains(strings.ToLower(string(openapi.V1)), "apisix") {
		t.Error("the contract names the gateway's former engine; it is the API Gateway")
	}

	ops := s.operations()
	if len(ops) == 0 {
		t.Fatal("the contract has no operations")
	}
	ids := map[string]string{}
	param := regexp.MustCompile(`\{([^}]+)\}`)
	for _, op := range ops {
		what := op.key()
		id, _ := op.Op["operationId"].(string)
		if id == "" {
			t.Errorf("%s: no operationId", what)
		} else if other, dup := ids[id]; dup {
			t.Errorf("%s: operationId %s already names %s", what, id, other)
		}
		ids[id] = what
		if s, _ := op.Op["summary"].(string); s == "" {
			t.Errorf("%s: no summary", what)
		}
		if tags, _ := op.Op["tags"].([]any); len(tags) == 0 {
			t.Errorf("%s: no tag", what)
		}
		perm, _ := op.Op["x-fuseone-permission"].(string)
		access, _ := op.Op["x-fuseone-access"].(string)
		switch {
		case perm != "" && access != "":
			t.Errorf("%s: both a permission and an access", what)
		case perm != "" && !regexp.MustCompile(`^[a-z][a-z0-9_]*:[a-z]+$`).MatchString(perm):
			t.Errorf("%s: permission %q", what, perm)
		case perm == "" && !slices.Contains(accesses, access):
			t.Errorf("%s: x-fuseone-permission or x-fuseone-access (%v) is required", what, accesses)
		}
		// A management write needs a person's session on top of its
		// permission: no token, however wide, makes one.
		if required, set := op.Op["x-fuseone-session-required"]; set && (required != true || perm == "") {
			t.Errorf("%s: x-fuseone-session-required is true, on an operation with a permission", what)
		}
		public := access == "public"
		if sec, set := op.Op["security"].([]any); public != (set && len(sec) == 0) {
			t.Errorf("%s: a public operation, and only one, has security: []", what)
		}
		// Credentials are refused with 401, and what they lack with 403.
		_, has401 := s.response(op, 401)
		_, has403 := s.response(op, 403)
		if has401 == public {
			t.Errorf("%s: documents 401: %v", what, has401)
		}
		if (perm != "" || access == "session") && !has403 || public && has403 {
			t.Errorf("%s: documents 403: %v", what, has403)
		}
		if _, has := s.response(op, 500); !has && !public {
			t.Errorf("%s: no 500", what)
		}
		declared := map[string]bool{}
		for _, list := range [][]any{asList(obj(obj(s.doc["paths"])[strings.TrimPrefix(op.Path, base)])["parameters"]), asList(op.Op["parameters"])} {
			for _, p := range list {
				pm := obj(p)
				if ref, ok := pm["$ref"].(string); ok {
					target, _ := s.resolve(ref)
					pm = obj(target)
				}
				if pm["in"] == "path" {
					declared[pm["name"].(string)] = true
				}
			}
		}
		for _, m := range param.FindAllStringSubmatch(op.Path, -1) {
			if !declared[m[1]] {
				t.Errorf("%s: path parameter %s is not declared", what, m[1])
			}
		}
		for _, body := range []map[string]any{obj(op.Op["requestBody"])} {
			if body == nil {
				continue
			}
			if _, ok := jsonRef(body); !ok {
				t.Errorf("%s: the request body is not a component schema", what)
			}
		}
		for status, r := range obj(op.Op["responses"]) {
			rm := obj(r)
			if ref, ok := rm["$ref"].(string); ok {
				target, found := s.resolve(ref)
				if !found {
					t.Errorf("%s %s: %s does not resolve", what, status, ref)
					continue
				}
				rm = obj(target)
			}
			if obj(rm["content"]) == nil {
				continue
			}
			if _, ok := jsonRef(rm); !ok && obj(obj(rm["content"])["application/yaml"]) == nil {
				t.Errorf("%s %s: the response is not a component schema", what, status)
			}
		}
	}

	// Every $ref resolves, and every component schema compiles.
	var walk func(v any, at string)
	walk = func(v any, at string) {
		switch x := v.(type) {
		case map[string]any:
			if ref, ok := x["$ref"].(string); ok {
				if _, found := s.resolve(ref); !found {
					t.Errorf("%s: $ref %s does not resolve", at, ref)
				}
			}
			for k, e := range x {
				walk(e, at+"/"+k)
			}
		case []any:
			for _, e := range x {
				walk(e, at)
			}
		}
	}
	walk(s.doc, "#")
	for name := range obj(obj(s.doc["components"])["schemas"]) {
		s.schema(t, "#/components/schemas/"+name)
	}
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

// router is /api/v1 behind a console session's authentication, with
// handlers that are never reached by what the tests send.
func router(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	apiv1.Mount(r, middleware.RequireAuth(contractSecret), apiv1.Deps{})
	return r
}

func TestTheRoutesAreTheContract(t *testing.T) {
	s := loadSpec(t)
	var served []string
	colon := regexp.MustCompile(`:([A-Za-z_]+)`)
	for _, rt := range router(t).Routes() {
		if strings.HasPrefix(rt.Path, base+"/") || rt.Path == base {
			served = append(served, rt.Method+" "+colon.ReplaceAllString(rt.Path, "{$1}"))
		}
	}
	slices.Sort(served)
	if len(served) == 0 {
		t.Fatal("nothing is served under " + base)
	}
	if want := s.keys(); !slices.Equal(served, want) {
		var extra, missing []string
		for _, k := range served {
			if !slices.Contains(want, k) {
				extra = append(extra, k)
			}
		}
		for _, k := range want {
			if !slices.Contains(served, k) {
				missing = append(missing, k)
			}
		}
		t.Fatalf("routes outside the contract: %v\ncontract operations not served: %v", extra, missing)
	}
}

func sessionWith(t *testing.T, perms ...string) string {
	t.Helper()
	claims := middleware.JWTClaims{UserID: uuid.New(), Username: "contract", Role: "contract", Permissions: perms,
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(contractSecret))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// concrete fills an operation's path parameters.
func concrete(path string) string {
	return regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, uuid.NewString())
}

func TestEachOperationNeedsWhatItDocuments(t *testing.T) {
	s := loadSpec(t)
	r := router(t)
	none := sessionWith(t)
	if len(s.operations()) == 0 {
		t.Fatal("the contract has no operations")
	}
	for _, op := range s.operations() {
		perm, _ := op.Op["x-fuseone-permission"].(string)
		access, _ := op.Op["x-fuseone-access"].(string)
		send := func(bearer string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(op.Method, concrete(op.Path), strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			if bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			return w
		}
		if access == "public" {
			continue // served in TestTheContractIsServed
		}
		if w := send(""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s without credentials: %d, want 401", op.key(), w.Code)
		}
		if perm == "" {
			continue
		}
		w := send(none)
		var body struct{ Error struct{ Code string } }
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusForbidden || body.Error.Code != "FORBIDDEN" {
			t.Errorf("%s without %s: %d %s, want 403 FORBIDDEN", op.key(), perm, w.Code, w.Body)
		}
		// Another permission of the same resource is not enough either.
		other := strings.Split(perm, ":")[0] + ":other"
		if w := send(sessionWith(t, other)); w.Code != http.StatusForbidden {
			t.Errorf("%s with %s only: %d, want 403", op.key(), other, w.Code)
		}
	}
}

func TestTheContractIsServed(t *testing.T) {
	r := router(t)
	for _, path := range []string{base + "/openapi.yaml"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/yaml") {
			t.Fatalf("%s: %d %q", path, w.Code, w.Header().Get("Content-Type"))
		}
		if w.Body.String() != string(openapi.V1) {
			t.Fatalf("%s is not the embedded contract", path)
		}
	}
}
