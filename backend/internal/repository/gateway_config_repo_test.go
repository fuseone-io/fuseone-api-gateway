// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/testdb"
)

func testPool(t *testing.T) (*pgxpool.Pool, string) { return testdb.Pool(t) }

func newEnv(t *testing.T, pool *pgxpool.Pool, slug string) uuid.UUID {
	return testdb.Env(t, pool, slug)
}

func raw(s string) json.RawMessage { return json.RawMessage(s) }

func TestGatewayConfigPutBumpsTheRevisionOnlyOnChange(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "a")

	rev, err := repo.Put(ctx, env, "routes", "1", raw(`{"id":"1","uri":"/a"}`))
	if err != nil || rev != 1 {
		t.Fatalf("first put: rev %d, err %v", rev, err)
	}
	if rev, _ = repo.Put(ctx, env, "routes", "1", raw(`{"uri": "/a", "id": "1"}`)); rev != 1 {
		t.Fatalf("same value (other formatting) bumped the revision to %d", rev)
	}
	if rev, _ = repo.Put(ctx, env, "routes", "1", raw(`{"id":"1","uri":"/b"}`)); rev != 2 {
		t.Fatalf("changed value: rev %d, want 2", rev)
	}
	if rev, _ = repo.Put(ctx, env, "upstreams", "u", raw(`{"id":"u"}`)); rev != 3 {
		t.Fatalf("second resource: rev %d, want 3", rev)
	}

	snap, err := repo.Snapshot(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Revision != 3 {
		t.Fatalf("snapshot revision %d", snap.Revision)
	}
	var got map[string][]map[string]any
	if err := json.Unmarshal(snap.JSON, &got); err != nil {
		t.Fatal(err)
	}
	if len(got["routes"]) != 1 || got["routes"][0]["uri"] != "/b" {
		t.Fatalf("routes: %v", got["routes"])
	}
	if len(got["upstreams"]) != 1 {
		t.Fatalf("upstreams: %v", got["upstreams"])
	}
	for _, kind := range ConfigKinds {
		if _, ok := got[kind]; !ok {
			t.Errorf("snapshot lacks %q (an empty list is expected)", kind)
		}
	}
}

func TestGatewayConfigDeleteBumpsOnlyWhenSomethingWentAway(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "a")

	_, _ = repo.Put(ctx, env, "routes", "1", raw(`{"id":"1"}`))
	if rev, err := repo.Delete(ctx, env, "routes", "1"); err != nil || rev != 2 {
		t.Fatalf("delete: rev %d, err %v", rev, err)
	}
	if rev, _ := repo.Delete(ctx, env, "routes", "1"); rev != 2 {
		t.Fatalf("deleting a missing resource bumped the revision to %d", rev)
	}
	snap, _ := repo.Snapshot(ctx, env)
	if string(snap.JSON) == "" || snap.Revision != 2 {
		t.Fatalf("snapshot %+v", snap)
	}
	var got map[string][]json.RawMessage
	_ = json.Unmarshal(snap.JSON, &got)
	if len(got["routes"]) != 0 {
		t.Fatalf("deleted route still there: %s", snap.JSON)
	}
}

func TestGatewayConfigEnvironmentsAreSeparate(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	a, b := newEnv(t, pool, "a"), newEnv(t, pool, "b")

	_, _ = repo.Put(ctx, a, "routes", "1", raw(`{"id":"1"}`))
	snap, err := repo.Snapshot(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string][]json.RawMessage
	_ = json.Unmarshal(snap.JSON, &got)
	if snap.Revision != 0 || len(got["routes"]) != 0 {
		t.Fatalf("environment b sees a's config: rev %d %s", snap.Revision, snap.JSON)
	}
}

func TestGatewayConfigRejectsUnknownKinds(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	env := newEnv(t, pool, "a")
	if _, err := repo.Put(context.Background(), env, "credentials", "1", raw(`{}`)); err == nil {
		t.Fatal("credentials accepted")
	}
}

func TestGatewayConfigReplaceAllIsOneRevision(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "a")
	_, _ = repo.Put(ctx, env, "routes", "old", raw(`{"id":"old"}`))

	all := map[string]map[string]json.RawMessage{
		"routes":   {"1": raw(`{"id":"1"}`), "2": raw(`{"id":"2"}`)},
		"services": {"s": raw(`{"id":"s"}`)},
	}
	rev, err := repo.ReplaceAll(ctx, env, all)
	if err != nil || rev != 2 {
		t.Fatalf("replace: rev %d, err %v", rev, err)
	}
	if rev, _ = repo.ReplaceAll(ctx, env, all); rev != 2 {
		t.Fatalf("replacing with the same set bumped the revision to %d", rev)
	}
	snap, _ := repo.Snapshot(ctx, env)
	var got map[string][]map[string]any
	_ = json.Unmarshal(snap.JSON, &got)
	if len(got["routes"]) != 2 || len(got["services"]) != 1 {
		t.Fatalf("after replace: %s", snap.JSON)
	}
	for _, r := range got["routes"] {
		if r["id"] == "old" {
			t.Fatal("old route survived the replace")
		}
	}
}

func TestGatewayConfigChangesAreNotified(t *testing.T) {
	pool, dsn := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "a")

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "LISTEN "+ConfigChannel); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Put(ctx, env, "routes", "1", raw(`{"id":"1"}`)); err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, err := conn.WaitForNotification(wctx)
	if err != nil {
		t.Fatalf("no notification: %v", err)
	}
	if n.Payload != env.String() {
		t.Fatalf("payload %q, want the environment id", n.Payload)
	}
}

func TestGatewayOnlyKindsAreKeptAndSurviveAnImport(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "a")

	if _, err := repo.Put(ctx, env, "platform_flows", "f1", raw(`{"id":"f1","plugins":{}}`)); err != nil {
		t.Fatal(err)
	}
	_, _ = repo.Put(ctx, env, "routes", "old", raw(`{"id":"old"}`))
	// an import from APISIX replaces the APISIX kinds only
	all := map[string]map[string]json.RawMessage{}
	for _, kind := range ConfigKinds {
		all[kind] = map[string]json.RawMessage{}
	}
	all["routes"]["new"] = raw(`{"id":"new"}`)
	if _, err := repo.ReplaceAll(ctx, env, all); err != nil {
		t.Fatal(err)
	}

	got, err := repo.List(ctx, env, "platform_flows")
	if err != nil || len(got) != 1 {
		t.Fatalf("platform flows after an import: %s, %v", got, err)
	}
	routes, _ := repo.List(ctx, env, "routes")
	if len(routes) != 1 || string(routes[0]) != `{"id": "new"}` {
		t.Fatalf("routes: %s", routes)
	}
	one, found, err := repo.Get(ctx, env, "platform_flows", "f1")
	if err != nil || !found || string(one) != `{"id": "f1", "plugins": {}}` {
		t.Fatalf("get: %s %v %v", one, found, err)
	}
	if _, found, _ := repo.Get(ctx, env, "platform_flows", "nope"); found {
		t.Fatal("found a missing flow")
	}

	snap, _ := repo.Snapshot(ctx, env)
	var s map[string][]map[string]any
	_ = json.Unmarshal(snap.JSON, &s)
	if len(s["platform_flows"]) != 1 {
		t.Fatalf("snapshot platform_flows: %v", s["platform_flows"])
	}
	if _, err := repo.List(ctx, env, "nope"); err == nil {
		t.Fatal("listed an unknown kind")
	}
}

// A snapshot since a revision already known reads no resources; one since
// an older revision is the whole snapshot, and a new environment's, from
// -1, is the empty one at revision 0.
func TestGatewayConfigSnapshotSinceAKnownRevision(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "a")

	empty, changed, err := repo.SnapshotSince(ctx, env, -1)
	if err != nil || !changed || empty.Revision != 0 || !strings.Contains(string(empty.JSON), `"routes":[]`) {
		t.Fatalf("new environment: %v %v %d %s", changed, err, empty.Revision, empty.JSON)
	}
	if _, changed, _ := repo.SnapshotSince(ctx, env, 0); changed {
		t.Fatal("revision 0 known: changed")
	}
	_, _ = repo.Put(ctx, env, "routes", "1", raw(`{"id":"1","uri":"/a"}`))
	_, _ = repo.Put(ctx, env, "upstreams", "u", raw(`{"id":"u"}`))
	full, _ := repo.Snapshot(ctx, env)
	for _, known := range []int64{2, 3, 99} {
		snap, changed, err := repo.SnapshotSince(ctx, env, known)
		if err != nil || changed || snap.Revision != 2 || snap.JSON != nil {
			t.Fatalf("since %d: %v %v %d %s", known, changed, err, snap.Revision, snap.JSON)
		}
	}
	for _, known := range []int64{-1, 0, 1} {
		snap, changed, err := repo.SnapshotSince(ctx, env, known)
		if err != nil || !changed || snap.Revision != 2 || string(snap.JSON) != string(full.JSON) {
			t.Fatalf("since %d: %v %v %d %s", known, changed, err, snap.Revision, snap.JSON)
		}
	}
}

func TestGatewayConfigRevision(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "a")
	if rev, err := repo.Revision(ctx, env); err != nil || rev != 0 {
		t.Fatalf("new environment: %d %v", rev, err)
	}
	_, _ = repo.Put(ctx, env, "routes", "1", raw(`{"id":"1"}`))
	_, _ = repo.Put(ctx, env, "routes", "2", raw(`{"id":"2"}`))
	if rev, err := repo.Revision(ctx, env); err != nil || rev != 2 {
		t.Fatalf("after two changes: %d %v", rev, err)
	}
}

func TestGatewayConfigInsertNeverReplaces(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "a")
	other := newEnv(t, pool, "b")

	if rev, err := repo.Insert(ctx, env, "platform_flows", "f", raw(`{"id":"f","name":"first"}`)); err != nil || rev != 1 {
		t.Fatalf("insert: rev %d, err %v", rev, err)
	}
	if _, err := repo.Insert(ctx, env, "platform_flows", "f", raw(`{"id":"f","name":"second"}`)); !errors.Is(err, ErrExists) {
		t.Fatalf("second insert: %v", err)
	}
	if v, _, _ := repo.Get(ctx, env, "platform_flows", "f"); !strings.Contains(string(v), "first") {
		t.Fatalf("replaced: %s", v)
	}
	if rev, _ := repo.Revision(ctx, env); rev != 1 {
		t.Fatalf("a refused insert moved the revision to %d", rev)
	}
	if _, err := repo.Insert(ctx, other, "platform_flows", "f", raw(`{"id":"f"}`)); err != nil {
		t.Fatalf("same id in another environment: %v", err)
	}
}

// A check runs under the environment's lock, with the change: two writes
// that each check the other is absent cannot both pass.
func TestGatewayConfigWriteChecksUnderTheLock(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "w")
	other := newEnv(t, pool, "w2")
	errTaken := errors.New("taken")
	claim := func(env uuid.UUID, id string) error {
		_, err := repo.Write(ctx, env, Write{Kind: "waf_profiles", ID: id,
			Value: raw(`{"id":"` + id + `","routes":["orders"]}`),
			Check: func(list Lister) error {
				rows, err := list("waf_profiles")
				if err != nil {
					return err
				}
				time.Sleep(50 * time.Millisecond) // the other write's window
				for _, r := range rows {
					if !strings.Contains(string(r), `"id":"`+id+`"`) {
						return errTaken
					}
				}
				return nil
			}})
		return err
	}
	results := make(chan error, 2)
	for _, id := range []string{"a", "b"} {
		go func(id string) { results <- claim(env, id) }(id)
	}
	errs := []error{<-results, <-results}
	failed := 0
	for _, err := range errs {
		if errors.Is(err, errTaken) {
			failed++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if failed != 1 {
		t.Fatalf("one of the two must fail: %v", errs)
	}
	rows, _ := repo.List(ctx, env, "waf_profiles")
	if len(rows) != 1 {
		t.Fatalf("profiles: %d", len(rows))
	}
	// another environment is not in the way
	if err := claim(other, "a"); err != nil {
		t.Fatalf("other environment: %v", err)
	}
	// a delete is checked the same way, and a check that fails keeps it
	if _, err := repo.Write(ctx, env, Write{Kind: "waf_profiles", ID: "a", Delete: true,
		Check: func(Lister) error { return errTaken }}); !errors.Is(err, errTaken) {
		t.Fatalf("delete refused: %v", err)
	}
	if rows, _ := repo.List(ctx, env, "waf_profiles"); len(rows) != 1 {
		t.Fatalf("after a refused delete: %d", len(rows))
	}
}

func TestGatewayConfigWritePreparesFromWhatIsStoredUnderTheLock(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "prep")
	if _, err := repo.Put(ctx, env, "routes", "r1", raw(`{"id":"r1","n":0}`)); err != nil {
		t.Fatal(err)
	}
	// twenty increments read, changed and written at once: none is lost
	add := func() error {
		_, err := repo.Write(ctx, env, Write{Kind: "routes", ID: "r1",
			Prepare: func(r Reader) (json.RawMessage, error) {
				v, found, err := r.Get("routes", "r1")
				if err != nil || !found {
					return nil, fmt.Errorf("get: %v %v", found, err)
				}
				var m map[string]any
				_ = json.Unmarshal(v, &m)
				m["n"] = m["n"].(float64) + 1
				return json.Marshal(m)
			}})
		return err
	}
	errs := make(chan error, 20)
	for range 20 {
		go func() { errs <- add() }()
	}
	for range 20 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	v, _, _ := repo.Get(ctx, env, "routes", "r1")
	if !strings.Contains(string(v), `"n": 20`) {
		t.Fatalf("lost increments: %s", v)
	}
	// a Prepare error writes nothing
	errNo := errors.New("no")
	if _, err := repo.Write(ctx, env, Write{Kind: "routes", ID: "r2",
		Prepare: func(Reader) (json.RawMessage, error) { return nil, errNo }}); !errors.Is(err, errNo) {
		t.Fatalf("prepare error: %v", err)
	}
	if _, found, _ := repo.Get(ctx, env, "routes", "r2"); found {
		t.Fatal("written despite the error")
	}
}

func TestGatewayConfigReaderFindsReferrersAndEntriesCarryTheirIDs(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "refs")
	other := newEnv(t, pool, "refs2")
	for id, v := range map[string]string{
		"b": `{"id":"b","upstream_id":"u1"}`,
		"a": `{"id":"a","upstream_id":"u1"}`,
		"n": `{"id":"n","upstream_id":7}`,
	} {
		if _, err := repo.Put(ctx, env, "routes", id, raw(v)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.Put(ctx, other, "routes", "x", raw(`{"id":"x","upstream_id":"u9"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Put(ctx, env, "consumers", "ann", raw(`{"username":"ann"}`)); err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	_, err := repo.Write(ctx, env, Write{Kind: "upstreams", ID: "u1", Delete: true,
		Prepare: func(r Reader) (json.RawMessage, error) {
			for _, id := range []string{"u1", "7", "u9", "u2"} {
				ref, err := r.Referrer("routes", "upstream_id", id)
				if err != nil {
					return nil, err
				}
				found[id] = ref
			}
			return nil, errors.New("keep")
		}})
	if err == nil || err.Error() != "keep" {
		t.Fatal(err)
	}
	// the first by id, numbers as text, and only this environment's
	want := map[string]string{"u1": "a", "7": "n", "u9": "", "u2": ""}
	for id, ref := range want {
		if found[id] != ref {
			t.Errorf("referrer of %s: %q, want %q", id, found[id], ref)
		}
	}
	entries, err := repo.Entries(ctx, env, "consumers")
	if err != nil || len(entries) != 1 || entries[0].ID != "ann" {
		t.Fatalf("entries: %+v %v", entries, err)
	}
}

// What a periodic check of an environment of 500 routes and 50 upstreams
// costs when nothing changed (`known`) and when it reads everything (`full`).
//
//	TEST_DATABASE_URL=... go test ./internal/repository -run '^$' -bench SnapshotSince -benchmem
func BenchmarkSnapshotSince(b *testing.B) {
	pool, _ := testdb.Pool(b)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := testdb.Env(b, pool, "bench")
	var rev int64
	put := func(kind, id string, value json.RawMessage) {
		b.Helper()
		n, err := repo.Put(ctx, env, kind, id, value)
		if err != nil || n != rev+1 {
			b.Fatalf("put %s/%s: want revision %d, got %d, err %v", kind, id, rev+1, n, err)
		}
		rev = n
	}
	for i := range 50 {
		put("upstreams", fmt.Sprint("u", i),
			raw(fmt.Sprintf(`{"id":"u%d","type":"roundrobin","nodes":{"10.0.0.%d:8080":1}}`, i, i)))
	}
	for i := range 500 {
		put("routes", fmt.Sprint("r", i), raw(fmt.Sprintf(
			`{"id":"r%d","uri":"/api/v1/items/%d/*","methods":["GET","POST"],"upstream_id":"u%d",`+
				`"plugins":{"limit-count":{"count":100,"time_window":60},"cors":{}}}`, i, i, i%50)))
	}
	full, err := repo.Snapshot(ctx, env)
	if err != nil || full.Revision != rev || rev != 550 || !json.Valid(full.JSON) {
		b.Fatalf("benchmark setup: last write %d, snapshot revision %d, %d bytes, err %v", rev, full.Revision, len(full.JSON), err)
	}
	b.Logf("revision %d, %d bytes", rev, len(full.JSON))
	for _, c := range []struct {
		name  string
		known int64
	}{{"known", rev}, {"full", rev - 1}} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				if _, changed, err := repo.SnapshotSince(ctx, env, c.known); err != nil || changed != (c.known < rev) {
					b.Fatal(changed, err)
				}
			}
		})
	}
}

func TestGatewayConfigBatchIsOneRevisionPlannedUnderTheLock(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "a")
	_, _ = repo.Put(ctx, env, "global_rules", "1", raw(`{"id":"1","plugins":{}}`))
	_, _ = repo.Put(ctx, env, "global_rules", "2", raw(`{"id":"2","plugins":{}}`))
	move := func(r BatchReader) ([]Write, error) {
		rules, err := r.Entries("global_rules")
		if err != nil {
			return nil, err
		}
		var ws []Write
		for _, e := range rules {
			ws = append(ws,
				Write{Kind: "platform_flows", ID: "global-" + e.ID, Value: raw(`{"id":"global-` + e.ID + `"}`)},
				Write{Kind: "global_rules", ID: e.ID, Delete: true})
		}
		return ws, nil
	}
	rev, err := repo.Batch(ctx, env, move)
	if err != nil || rev != 3 {
		t.Fatalf("batch: rev %d, err %v", rev, err)
	}
	snap, _ := repo.Snapshot(ctx, env)
	var got map[string][]map[string]any
	_ = json.Unmarshal(snap.JSON, &got)
	if len(got["global_rules"]) != 0 || len(got["platform_flows"]) != 2 {
		t.Fatalf("after the batch: %s", snap.JSON)
	}
	// nothing left to do: no new revision
	if rev, err = repo.Batch(ctx, env, move); err != nil || rev != 3 {
		t.Fatalf("empty batch: rev %d, err %v", rev, err)
	}
	// an error leaves everything as it was
	_, _ = repo.Put(ctx, env, "global_rules", "3", raw(`{"id":"3"}`))
	_, err = repo.Batch(ctx, env, func(r BatchReader) ([]Write, error) {
		return []Write{{Kind: "global_rules", ID: "3", Delete: true}, {Kind: "nope", ID: "x"}}, nil
	})
	if err == nil {
		t.Fatal("a write of an unknown kind went through")
	}
	if _, found, _ := repo.Get(ctx, env, "global_rules", "3"); !found {
		t.Fatal("a failed batch deleted a resource")
	}
}

// The referrer lookup of a DELETE (is this upstream still used?) is an
// index lookup, not a scan of the environment's resources of that kind.
func TestReferrerLookupsUseAnIndex(t *testing.T) {
	pool, _ := testPool(t)
	ctx := context.Background()
	env := newEnv(t, pool, "a")
	if _, err := pool.Exec(ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
		SELECT $1, 'routes', 'r' || i, jsonb_build_object('upstream_id', 'u' || (i % 50), 'service_id', 's' || (i % 50),
			'plugin_config_id', 'p' || (i % 50), 'group_id', 'g' || (i % 50)), 1
		FROM generate_series(1, 2000) i`, env); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE gateway_resources`); err != nil {
		t.Fatal(err)
	}
	for _, field := range referenceFields {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(ctx, "EXPLAIN "+referrerQuery(field), env, "routes", "1")
		if err != nil {
			t.Fatal(err)
		}
		var all []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			all = append(all, line)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = tx.Rollback(ctx)
		if text := strings.Join(all, "\n"); !strings.Contains(text, "gateway_resources_ref_"+field) {
			t.Errorf("%s: no index used:\n%s", field, text)
		}
	}
}

// go test -run x -bench Referrer ./internal/repository (with TEST_DATABASE_URL)
func BenchmarkReferrerAmong10kRoutes(b *testing.B) {
	pool, _ := testdb.Pool(b)
	ctx := context.Background()
	env := testdb.Env(b, pool, "b")
	if _, err := pool.Exec(ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
		SELECT $1, 'routes', 'r' || i, jsonb_build_object('id', 'r' || i, 'uri', '/' || i, 'upstream_id', 'u' || (i % 500)), 1
		FROM generate_series(1, 10000) i`, env); err != nil {
		b.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE gateway_resources`); err != nil {
		b.Fatal(err)
	}
	repo := NewGatewayConfigRepository(pool)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := repo.Write(ctx, env, Write{Kind: "upstreams", ID: "none", Delete: true, Prepare: func(r Reader) (json.RawMessage, error) {
			_, err := r.Referrer("routes", "upstream_id", "nobody")
			return nil, err
		}})
		if err != nil {
			b.Fatal(err)
		}
	}
}

// ReadAll reads an environment's kinds as one revision, with their ids.
func TestReadAllReadsTheKindsWithTheirIDs(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "a")
	if _, err := repo.Put(ctx, env, "upstreams", "u1", raw(`{"id":"u1"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Put(ctx, env, "consumers", "ann", raw(`{"username":"ann"}`)); err != nil {
		t.Fatal(err)
	}
	all, rev, err := repo.ReadAll(ctx, env, []string{"upstreams", "consumers", "routes"})
	if err != nil {
		t.Fatal(err)
	}
	if rev != 2 || len(all["upstreams"]) != 1 || all["consumers"][0].ID != "ann" || len(all["routes"]) != 0 {
		t.Fatalf("revision %d, read %v", rev, all)
	}
	if _, _, err := repo.ReadAll(ctx, env, []string{"nope"}); err == nil {
		t.Fatal("an unknown kind was read")
	}
}
