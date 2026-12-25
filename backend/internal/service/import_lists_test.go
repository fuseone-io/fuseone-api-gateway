// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func TestConvertingGlobalRulesChecksListsBeforePublishing(t *testing.T) {
	for _, mode := range []string{"convert", "import"} {
		t.Run(mode, func(t *testing.T) {
			pool, _ := testdb.Pool(t)
			env := testdb.Env(t, pool, "prod")
			repo := repository.NewGatewayConfigRepository(pool)
			ctx := context.Background()
			input := func() map[string]map[string]json.RawMessage {
				return map[string]map[string]json.RawMessage{
					"global_rules": {
						"1": json.RawMessage(`{"id":"1","plugins":{"cors":{}}}`),
						"2": json.RawMessage(`{"id":"2","plugins":{"ip-restriction":{"whitelist":["$list://offices"]}}}`),
					},
				}
			}
			if mode == "convert" {
				if _, err := repo.ReplaceAll(ctx, env, input()); err != nil {
					t.Fatal(err)
				}
			}
			run := func() error {
				if mode == "convert" {
					_, err := ConvertGlobalRules(ctx, repo, env)
					return err
				}
				_, err := (GatewayImport{repo}).ReplaceAll(ctx, env, input())
				return err
			}
			revision := func() int64 {
				n, err := repo.Revision(ctx, env)
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
			check := func(kind, id string, want bool) {
				t.Helper()
				if _, ok, err := repo.Get(ctx, env, kind, id); err != nil || ok != want {
					t.Fatalf("%s/%s present=%v, want %v, err=%v", kind, id, ok, want, err)
				}
			}
			before := revision()
			if err := run(); err == nil || !strings.Contains(err.Error(), "list offices") {
				t.Fatalf("missing list: %v", err)
			}
			if revision() != before {
				t.Fatal("a failed conversion changed the revision")
			}
			for _, id := range []string{"1", "2"} {
				check("platform_flows", "global-"+id, false)
				check("global_rules", id, mode == "convert")
			}
			rev, err := repo.Insert(ctx, env, "lists", "offices", json.RawMessage(`{"id":"offices","kind":"ip","items":[{"value":"192.0.2.1"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			if err = run(); err != nil {
				t.Fatal(err)
			}
			if revision() != rev+1 {
				t.Fatal("conversion should take one revision")
			}
			for _, id := range []string{"1", "2"} {
				check("platform_flows", "global-"+id, true)
				check("global_rules", id, false)
			}
			check("lists", "offices", true)
			if err = run(); err != nil {
				t.Fatal(err)
			}
			if revision() != rev+1 {
				t.Fatal("identical input changed the revision")
			}
		})
	}
}
