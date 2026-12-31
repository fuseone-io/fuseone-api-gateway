// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"github.com/fuseone/api-gateway/api/openapi"
)

// The contract's base, and where its schemas are compiled from.
const (
	base    = "/api/v1"
	specURL = "file:///openapi-v1.json"
)

var methods = []string{"get", "post", "put", "patch", "delete", "head", "options", "trace"}

// spec is the contract, read as JSON reads it.
type spec struct {
	doc      map[string]any
	compiler *jsonschema.Compiler
	schemas  map[string]*jsonschema.Schema
}

// operation is one method on one path of the contract.
type operation struct {
	Method string // upper case
	Path   string // with its base, as /api/v1/apis/{id}
	Op     map[string]any
}

func (o operation) key() string { return o.Method + " " + o.Path }

func loadSpec(t *testing.T) *spec {
	t.Helper()
	var raw any
	if err := yaml.Unmarshal(openapi.V1, &raw); err != nil {
		t.Fatalf("the contract is not YAML: %v", err)
	}
	asJSON, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("the contract is not JSON-compatible: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(asJSON, &doc); err != nil {
		t.Fatal(err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(asJSON))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	if err := c.AddResource(specURL, inst); err != nil {
		t.Fatalf("the contract cannot be read as schemas: %v", err)
	}
	return &spec{doc: doc, compiler: c, schemas: map[string]*jsonschema.Schema{}}
}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// operations of the contract, in a stable order.
func (s *spec) operations() []operation {
	var ops []operation
	paths := obj(s.doc["paths"])
	names := make([]string, 0, len(paths))
	for p := range paths {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		item := obj(paths[p])
		for _, m := range methods {
			if op := obj(item[m]); op != nil {
				ops = append(ops, operation{Method: strings.ToUpper(m), Path: base + p, Op: op})
			}
		}
	}
	return ops
}

// schema compiles the component a $ref names, once.
func (s *spec) schema(t *testing.T, ref string) *jsonschema.Schema {
	t.Helper()
	if sch, ok := s.schemas[ref]; ok {
		return sch
	}
	if !strings.HasPrefix(ref, "#/components/schemas/") {
		t.Fatalf("schema %q: request and response schemas are components", ref)
	}
	sch, err := s.compiler.Compile(specURL + ref)
	if err != nil {
		t.Fatalf("schema %s: %v", ref, err)
	}
	s.schemas[ref] = sch
	return sch
}

// resolve follows a local $ref.
func (s *spec) resolve(ref string) (any, bool) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	var cur any = s.doc
	for _, part := range strings.Split(ref[2:], "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		m := obj(cur)
		if m == nil {
			return nil, false
		}
		next, ok := m[part]
		if !ok {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// response is the response the operation documents for status, following
// a $ref to a component response.
func (s *spec) response(op operation, status int) (map[string]any, bool) {
	responses := obj(op.Op["responses"])
	r, ok := responses[fmt.Sprint(status)]
	if !ok {
		return nil, false
	}
	m := obj(r)
	if ref, ok := m["$ref"].(string); ok {
		target, found := s.resolve(ref)
		if !found {
			return nil, false
		}
		m = obj(target)
	}
	return m, m != nil
}

// jsonRef is the schema $ref of a body's application/json content.
func jsonRef(body map[string]any) (string, bool) {
	content := obj(body["content"])
	media := obj(content["application/json"])
	schema := obj(media["schema"])
	ref, ok := schema["$ref"].(string)
	return ref, ok
}

// match finds the operation for a request: a path segment in braces
// matches any segment, and a static one wins over it.
func (s *spec) match(method, path string) (operation, bool) {
	segs := strings.Split(strings.TrimSuffix(path, "/"), "/")
	best, bestScore, found := operation{}, -1, false
	for _, op := range s.operations() {
		if op.Method != method {
			continue
		}
		tpl := strings.Split(op.Path, "/")
		if len(tpl) != len(segs) {
			continue
		}
		score, ok := 0, true
		for i := range tpl {
			switch {
			case strings.HasPrefix(tpl[i], "{") && strings.HasSuffix(tpl[i], "}"):
				ok = ok && segs[i] != ""
			case tpl[i] == segs[i]:
				score++
			default:
				ok = false
			}
		}
		if ok && score > bestScore {
			best, bestScore, found = op, score, true
		}
	}
	return best, found
}

// validate checks a JSON body against the schema a $ref names.
func (s *spec) validate(t *testing.T, ref string, body []byte, what string) {
	t.Helper()
	if err := s.fits(t, ref, body); err != nil {
		t.Errorf("%s does not match %s: %v", what, ref, err)
	}
}

// fits is why body does not match the schema ref, if it does not.
func (s *spec) fits(t *testing.T, ref string, body []byte) error {
	t.Helper()
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	return s.schema(t, ref).Validate(inst)
}

// checkExchange checks a request sent and the response to it against the
// operation they belong to, and returns the operation's key. A request the
// contract's schema does not admit must be refused; one it admits may still
// be, for what a schema cannot say.
func (s *spec) checkExchange(t *testing.T, method, path string, reqBody []byte, status int, header http.Header, respBody []byte) string {
	t.Helper()
	path, _, _ = strings.Cut(path, "?")
	op, ok := s.match(method, path)
	if !ok {
		t.Errorf("%s %s is not in the contract", method, path)
		return ""
	}
	what := op.key()
	if reqBody != nil {
		if body := obj(op.Op["requestBody"]); body != nil {
			if ref, ok := jsonRef(body); ok {
				if err := s.fits(t, ref, reqBody); err != nil && (status < 400 || status >= 500) {
					t.Errorf("%s answered %d for a request %s does not admit: %v", what, status, ref, err)
				}
			}
		}
	}
	resp, ok := s.response(op, status)
	if !ok {
		t.Errorf("%s answered %d, which the contract does not document", what, status)
		return what
	}
	if ref, ok := jsonRef(resp); ok {
		if ct := header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("%s %d: Content-Type %q, want application/json", what, status, ct)
		}
		s.validate(t, ref, respBody, fmt.Sprintf("%s %d response", what, status))
	}
	return what
}

// keys of the contract's operations.
func (s *spec) keys() []string {
	var out []string
	for _, op := range s.operations() {
		out = append(out, op.key())
	}
	slices.Sort(out)
	return out
}
