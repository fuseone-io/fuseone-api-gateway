// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
)

// Batch plans and applies writes with the store's lock held, as the
// repository does in one transaction.
func (m *memStore) Batch(_ context.Context, env uuid.UUID, plan func(repository.BatchReader) ([]repository.Write, error)) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	writes, err := plan(memBatchReader{memReader{m, env}})
	if err != nil {
		return 0, err
	}
	for _, w := range writes {
		b := m.bucket(env, w.Kind)
		if w.Delete {
			delete(b, w.ID)
		} else {
			b[w.ID] = w.Value
		}
	}
	if len(writes) > 0 {
		m.writes++
	}
	return int64(m.writes), nil
}

type memBatchReader struct{ memReader }

func (r memBatchReader) Entries(kind string) ([]repository.Entry, error) {
	b := r.m.bucket(r.env, kind)
	out := []repository.Entry{}
	for _, id := range slices.Sorted(maps.Keys(b)) {
		out = append(out, repository.Entry{ID: id, Value: b[id]})
	}
	return out, nil
}

func TestGlobalRulesBecomePreFlowsInOneRevision(t *testing.T) {
	env := uuid.New()
	store := newMemStore(env)
	rules := store.bucket(env, "global_rules")
	rules["1"] = json.RawMessage(`{"id":"1","plugins":{"cors":{}},"create_time":1}`)
	rules["edge rule"] = json.RawMessage(`{"id":"edge rule","plugins":{"ip-restriction":{"whitelist":["10.0.0.0/8"]}}}`)
	rules[SystemGlobalRuleID] = json.RawMessage(`{"id":"fuseone_platform","plugins":{"request-id":{}}}`)
	store.bucket(env, "platform_flows")["mine"] = json.RawMessage(`{"id":"mine","priority":5,"plugins":{}}`)

	n, err := ConvertGlobalRules(context.Background(), store, env)
	if err != nil || n != 3 || store.writes != 1 {
		t.Fatalf("converted %d (writes %d): %v", n, store.writes, err)
	}
	if len(rules) != 0 {
		t.Fatalf("global rules left: %v", rules)
	}
	flows := store.bucket(env, "platform_flows")
	if len(flows) != 4 || flows["mine"] == nil {
		t.Fatalf("flows %v", slices.Sorted(maps.Keys(flows)))
	}
	var one map[string]any
	_ = json.Unmarshal(flows["global-1"], &one)
	if one["stage"] != "pre" || one["priority"] != float64(GlobalRuleFlowPriority) ||
		one["plugins"].(map[string]any)["cors"] == nil || one["id"] != "global-1" {
		t.Fatalf("global-1: %v", one)
	}
	for _, unconditional := range []string{"uris", "hosts", "methods", "vars", "create_time"} {
		if _, has := one[unconditional]; has {
			t.Fatalf("global-1 has %s: %v", unconditional, one)
		}
	}
	// an id a flow cannot have is made one
	if flows["global-edge-rule"] == nil {
		t.Fatalf("flows %v", slices.Sorted(maps.Keys(flows)))
	}
	var system map[string]any
	_ = json.Unmarshal(flows[SystemFlowID], &system)
	if system["system"] != true || system["priority"] != float64(SystemFlowPriority) {
		t.Fatalf("system flow %v", system)
	}
	if err := validFlowValue(flows["global-1"]); err != nil {
		t.Fatal(err)
	}

	// nothing left: no revision
	if n, err := ConvertGlobalRules(context.Background(), store, env); err != nil || n != 0 || store.writes != 1 {
		t.Fatalf("second pass: %d (writes %d): %v", n, store.writes, err)
	}
}

// validFlowValue: a converted flow passes the checks of the flow API (which
// lives in the handler package; here what fuseone-gw needs to parse it).
func validFlowValue(raw json.RawMessage) error {
	var f struct {
		ID       string         `json:"id"`
		Stage    string         `json:"stage"`
		Priority int64          `json:"priority"`
		Plugins  map[string]any `json:"plugins"`
	}
	return json.Unmarshal(raw, &f)
}

// A global rule written to an environment on the FuseOne Gateway (by a
// restore, a promotion, a script on the Admin API) becomes its flow.
func TestGlobalRulesWrittenToTheGatewayAreFlows(t *testing.T) {
	env := uuid.New()
	store := newMemStore(env)
	c := NewStoreAdminClient(store, env, nil, zap.NewNop())
	ctx := context.Background()
	if _, err := c.CreateWithID(ctx, "global_rules", "7", json.RawMessage(`{"plugins":{"cors":{}}}`)); err != nil {
		t.Fatal(err)
	}
	if len(store.bucket(env, "global_rules")) != 0 {
		t.Fatal("stored as a global rule")
	}
	var flow map[string]any
	if err := json.Unmarshal(store.bucket(env, "platform_flows")["global-7"], &flow); err != nil || flow["stage"] != "pre" {
		t.Fatalf("flow %v: %v", flow, err)
	}
	if _, err := c.Create(ctx, "global_rules", json.RawMessage(`{"plugins":{"cors":{}}}`)); err != nil {
		t.Fatal(err)
	}
	if n := len(store.bucket(env, "platform_flows")); n != 2 {
		t.Fatalf("%d flows", n)
	}
	if _, err := c.Patch(ctx, "global_rules", "7", json.RawMessage(`{"plugins":{}}`)); err == nil {
		t.Fatal("a patch of a converted rule went through")
	}
	// deleting the rule deletes its flow
	if err := c.Delete(ctx, "global_rules", "7"); err != nil {
		t.Fatal(err)
	}
	if _, left := store.bucket(env, "platform_flows")["global-7"]; left {
		t.Fatal("the flow of a deleted rule was kept")
	}
	// the platform's own policies are not removed this way
	store.bucket(env, "platform_flows")[SystemFlowID] = SystemFlow(map[string]any{})
	if err := c.Delete(ctx, "global_rules", SystemGlobalRuleID); err == nil {
		t.Fatal("the system flow was deleted through the global rules API")
	}
}
