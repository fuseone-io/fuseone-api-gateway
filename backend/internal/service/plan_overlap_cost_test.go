// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/repository"
)

// routesView is an environment with the API's route and n routes of other
// APIs, apart from it, on paths as a catalog has them.
func routesView(n int) repository.AdhesionView {
	others := map[string]string{}
	for i := 0; i < n; i++ {
		id := "r" + strconv.Itoa(i)
		var uri string
		switch i % 4 {
		case 0:
			uri = fmt.Sprintf("/svc%d/*", i)
		case 1:
			uri = fmt.Sprintf("/svc%d/items/:id", i)
		case 2:
			uri = fmt.Sprintf("/svc%d/list", i)
		default:
			uri = fmt.Sprintf("/orders/list/v%d", i)
		}
		others[id] = fmt.Sprintf(`{"id":%q,"uri":%q,"methods":["GET"]}`, id, uri)
	}
	return view(overlapView(ownPrefix, others, nil))
}

// The check in memory, as the routes grow: no overlap is found, so each
// route of the environment is looked at.
func BenchmarkOverlapCheck(b *testing.B) {
	for _, n := range []int{100, 1000, 10000, 50000} {
		v := routesView(n)
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if bs := verifyAdhesion(v, "svc", false); len(bs) != 1 {
					// r3, r7...: /orders/list/vN under /orders/*
					_ = bs
				}
			}
		})
	}
}

// What a generic write costs, as the environment's routes grow, with an
// API adhered there and without: FUSEONE_OVERLAP_COST=1 to run it. The
// median of repeated writes is logged.
func TestOverlapCheckCost(t *testing.T) {
	if os.Getenv("FUSEONE_OVERLAP_COST") == "" {
		t.Skip("FUSEONE_OVERLAP_COST is not set")
	}
	for _, n := range []int{100, 1000, 5000, 10000} {
		for _, adhered := range []int{0, 1, 20} {
			if adhered == 20 && n != 10000 {
				continue
			}
			f := newAdhesionFixture(t, true)
			for a := 0; a < adhered; a++ {
				api := f.apiAt(fmt.Sprintf("orders%d", a), fmt.Sprintf("/orders%d", a), "/list", `["GET"]`)
				if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
					t.Fatal(err)
				}
			}
			_, err := f.pool.Exec(f.ctx, `SELECT set_config('fuseone.gateway_writer', 'checked', false)`)
			f.must(err)
			tx, err := f.pool.Begin(f.ctx)
			f.must(err)
			_, err = tx.Exec(f.ctx, `SELECT set_config('fuseone.gateway_writer', 'checked', true)`)
			f.must(err)
			_, err = tx.Exec(f.ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
				SELECT $1, 'routes', 'r' || i, jsonb_build_object('id', 'r' || i, 'uri', '/svc' || i || '/*',
					'methods', jsonb_build_array('GET')), 1 FROM generate_series(1, $2) AS i`, f.env, n)
			f.must(err)
			f.must(tx.Commit(f.ctx))
			var took []time.Duration
			for i := 0; i < 15; i++ {
				start := time.Now()
				_, err := f.store.Put(f.ctx, f.env, "routes", "probe", json.RawMessage(
					fmt.Sprintf(`{"id":"probe","uri":"/probe/*","desc":"%d"}`, i)))
				took = append(took, time.Since(start))
				f.must(err)
			}
			sort.Slice(took, func(a, b int) bool { return took[a] < took[b] })
			t.Logf("routes=%d adhered=%d median=%v p90=%v", n, adhered, took[7], took[13])
		}
	}
}
