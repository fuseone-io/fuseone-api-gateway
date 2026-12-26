// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elastic/go-elasticsearch/v8"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
)

// fakeES records the requests an Elasticsearch client sends.
type fakeES struct {
	mu       sync.Mutex
	requests []string // method path
	bodies   map[string][]byte
}

func newFakeES(t *testing.T) (*fakeES, *elasticsearch.Client) {
	t.Helper()
	f := &fakeES{bodies: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		key := r.Method + " " + r.URL.Path
		f.requests = append(f.requests, key)
		f.bodies[key] = body
		f.mu.Unlock()
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"acknowledged":true,"errors":false,"items":[]}`))
	}))
	t.Cleanup(srv.Close)
	client, err := elasticsearch.NewClient(elasticsearch.Config{Addresses: []string{srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	return f, client
}

// Two environments' rows of one route and minute are two documents, each
// with its environment.
func TestElasticsearchMetricsKeepEnvironmentsApart(t *testing.T) {
	f, client := newFakeES(t)
	repo := NewESMetricsRepository(client, "fo")
	prod, stage := uuid.New(), uuid.New()
	ts := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	if err := repo.BatchUpsertMinute(context.Background(), []model.MetricsRow{
		{Ts: ts, EnvironmentID: prod, RouteID: "42", RequestsTotal: 7},
		{Ts: ts, EnvironmentID: stage, RouteID: "42", RequestsTotal: 3},
	}); err != nil {
		t.Fatal(err)
	}
	ids, envs := map[string]bool{}, map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(f.bodies["POST /_bulk"]))
	for sc.Scan() {
		var line map[string]any
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		if meta, ok := line["index"].(map[string]any); ok {
			ids[meta["_id"].(string)] = true
			continue
		}
		env, _ := line["environment_id"].(string)
		envs[env] = true
	}
	if len(ids) != 2 || !envs[prod.String()] || !envs[stage.String()] {
		t.Errorf("ids %v, environments %v: want two documents, one per environment", ids, envs)
	}
}

// A query names its environments; uuid.Nil also takes the documents
// written before metrics had an environment (without the field).
func TestElasticsearchFilterOfEnvironments(t *testing.T) {
	prod := uuid.New()
	for _, c := range []struct {
		envs      []uuid.UUID
		want      []string
		orMissing bool
	}{
		{[]uuid.UUID{prod}, []string{prod.String()}, false},
		{[]uuid.UUID{prod, uuid.Nil}, []string{prod.String(), uuid.Nil.String()}, true},
		{nil, nil, false},
	} {
		_, must := esResolveFilter(MetricsFilter{Environments: c.envs, RangeStr: "1h"})
		raw, _ := json.Marshal(must)
		q := string(raw)
		if c.envs == nil {
			if strings.Contains(q, "environment_id") {
				t.Errorf("no environment named, yet %s", q)
			}
			continue
		}
		for _, id := range c.want {
			if !strings.Contains(q, `"environment_id":[`) || !strings.Contains(q, id) {
				t.Errorf("%v: %s lacks a terms clause with %s", c.envs, q, id)
			}
		}
		if got := strings.Contains(q, `"must_not":{"exists":{"field":"environment_id"}}`); got != c.orMissing {
			t.Errorf("%v: documents without an environment taken = %v, want %v (%s)", c.envs, got, c.orMissing, q)
		}
	}
}

// The schema maps environment_id as a keyword in the template (new daily
// indices) and in the indices that exist already.
func TestElasticsearchSchemaMapsTheEnvironment(t *testing.T) {
	f, client := newFakeES(t)
	if err := EnsureElasticsearchSchema(context.Background(), client, "fo"); err != nil {
		t.Fatal(err)
	}
	if tpl := string(f.bodies["PUT /_index_template/fo-metrics-tpl"]); !strings.Contains(tpl, `"environment_id":{"type":"keyword"}`) {
		t.Errorf("template: %s", tpl)
	}
	mapping, ok := f.bodies["PUT /fo-metrics-*/_mapping"]
	if !ok || !strings.Contains(string(mapping), `"environment_id":{"type":"keyword"}`) {
		t.Errorf("existing indices not mapped: requests %v, body %s", f.requests, mapping)
	}
}
