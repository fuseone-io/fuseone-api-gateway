// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// fakeAdmin is a minimal APISIX Admin API: PUT/POST/PATCH store, GET reads
// back what is stored plus a field APISIX adds (to tell the read-back value
// from the request), DELETE removes.
type fakeAdmin struct {
	mu   sync.Mutex
	objs map[string]map[string]any // "routes/1" -> value
	next int
	// noStream answers stream routes as an APISIX without stream_proxy.
	noStream bool
}

func (f *fakeAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/apisix/admin/")
	body, _ := io.ReadAll(r.Body)
	var in map[string]any
	_ = json.Unmarshal(body, &in)
	if in != nil && in["fail"] == true {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error_msg":"invalid"}`))
		return
	}
	reply := func(key string, value map[string]any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"key": "/apisix/" + key, "value": value})
	}
	switch r.Method {
	case http.MethodPost:
		f.next++
		id := strings.Repeat("0", 19) + string(rune('0'+f.next))
		in["id"] = id
		f.objs[path+"/"+id] = in
		reply(path+"/"+id, in)
	case http.MethodPut:
		in["id"] = path[strings.LastIndex(path, "/")+1:]
		f.objs[path] = in
		reply(path, in)
	case http.MethodPatch:
		for k, v := range in {
			f.objs[path][k] = v
		}
		reply(path, f.objs[path])
	case http.MethodGet:
		if f.noStream && path == "stream_routes" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error_msg":"stream mode is disabled, can not add stream routes"}`))
			return
		}
		if !strings.Contains(path, "/") { // a list
			var list []map[string]any
			for key, v := range f.objs {
				if strings.HasPrefix(key, path+"/") {
					shown := map[string]any{}
					for k, val := range v {
						// APISIX never returns a certificate's private keys
						if path != "ssls" || (k != "key" && k != "keys") {
							shown[k] = val
						}
					}
					list = append(list, map[string]any{"key": "/apisix/" + key, "value": shown})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"list": list, "total": len(list)})
			return
		}
		v, ok := f.objs[path]
		if !ok {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"message":"Key not found"}`))
			return
		}
		out := map[string]any{"update_time": 1}
		for k, val := range v {
			// APISIX never returns a certificate's private keys
			if strings.HasPrefix(path, "ssls/") && (k == "key" || k == "keys") {
				continue
			}
			out[k] = val
		}
		reply(path, out)
	case http.MethodDelete:
		delete(f.objs, path)
		_, _ = w.Write([]byte(`{"deleted":"1"}`))
	}
}

type recorded struct {
	op, kind, id string
	env          uuid.UUID
	value        map[string]any
}

type fakeRecorder struct {
	mu   sync.Mutex
	got  []recorded
	fail bool
}

func (r *fakeRecorder) Put(_ context.Context, env uuid.UUID, kind, id string, value json.RawMessage) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return 0, errors.New("db down")
	}
	var v map[string]any
	_ = json.Unmarshal(value, &v)
	r.got = append(r.got, recorded{"put", kind, id, env, v})
	return int64(len(r.got)), nil
}

func (r *fakeRecorder) Get(_ context.Context, env uuid.UUID, kind, id string) (json.RawMessage, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.got) - 1; i >= 0; i-- {
		g := r.got[i]
		if g.env == env && g.kind == kind && g.id == id {
			if g.op == "delete" {
				return nil, false, nil
			}
			b, _ := json.Marshal(g.value)
			return b, true, nil
		}
	}
	return nil, false, nil
}

func (r *fakeRecorder) Delete(_ context.Context, env uuid.UUID, kind, id string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, recorded{"delete", kind, id, env, nil})
	return int64(len(r.got)), nil
}

func newRecordingClient(t *testing.T) (*APISIXClient, *fakeRecorder, uuid.UUID) {
	t.Helper()
	srv := httptest.NewServer(&fakeAdmin{objs: map[string]map[string]any{}})
	t.Cleanup(srv.Close)
	c := NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
	rec := &fakeRecorder{}
	env := uuid.New()
	c.SetRecorder(rec, func(context.Context) (uuid.UUID, bool) { return env, true })
	return c, rec, env
}

func TestWritesAreRecordedWithTheStoredValue(t *testing.T) {
	c, rec, env := newRecordingClient(t)
	ctx := context.Background()

	if _, err := c.CreateWithID(ctx, "routes", "r1", json.RawMessage(`{"uri":"/a"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Patch(ctx, "routes", "r1", json.RawMessage(`{"desc":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Create(ctx, "upstreams", json.RawMessage(`{"type":"roundrobin"}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "routes", "r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateWithID(ctx, "protos", "hello", json.RawMessage(`{"content":"syntax = \"proto3\";"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateWithID(ctx, "stream_routes", "s1", json.RawMessage(`{"server_port":9100}`)); err != nil {
		t.Fatal(err)
	}

	if len(rec.got) != 6 {
		t.Fatalf("recorded %d changes: %+v", len(rec.got), rec.got)
	}
	put := rec.got[0]
	if put.op != "put" || put.kind != "routes" || put.id != "r1" || put.env != env {
		t.Fatalf("first: %+v", put)
	}
	// The value read back from APISIX, not the request.
	if put.value["update_time"] == nil || put.value["uri"] != "/a" {
		t.Fatalf("first value: %v", put.value)
	}
	if v := rec.got[1].value; v["uri"] != "/a" || v["desc"] != "x" {
		t.Fatalf("patch should record the merged value: %v", v)
	}
	if up := rec.got[2]; up.kind != "upstreams" || up.id != "00000000000000000001" {
		t.Fatalf("POST should record the id APISIX gave: %+v", up)
	}
	if del := rec.got[3]; del.op != "delete" || del.kind != "routes" || del.id != "r1" {
		t.Fatalf("delete: %+v", del)
	}
	// grpc-transcode's protos reach the data planes too
	if p := rec.got[4]; p.kind != "protos" || p.id != "hello" || p.value["content"] == nil {
		t.Fatalf("protos: %+v", p)
	}
	// and so do stream routes, for the stream proxy
	if s := rec.got[5]; s.kind != "stream_routes" || s.id != "s1" || s.value["server_port"] == nil {
		t.Fatalf("stream routes: %+v", s)
	}
}

func TestOnlyGatewayKindsAreRecorded(t *testing.T) {
	c, rec, _ := newRecordingClient(t)
	ctx := context.Background()
	for _, resource := range []string{"secrets", "secrets/vault/x", "consumers/ann/credentials"} {
		if _, err := c.CreateWithID(ctx, resource, "x", json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.got) != 0 {
		t.Fatalf("recorded %+v", rec.got)
	}
}

// Secret managers live at secrets/<manager>/<id>: recorded as the kind
// secrets with the id <manager>/<id>, as the data planes look them up.
func TestSecretManagersAreRecordedByManagerAndID(t *testing.T) {
	c, rec, _ := newRecordingClient(t)
	ctx := context.Background()
	if _, err := c.CreateWithID(ctx, "secrets/vault", "1", json.RawMessage(`{"uri":"http://vault:8200"}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "secrets/vault", "1"); err != nil {
		t.Fatal(err)
	}
	if len(rec.got) != 2 {
		t.Fatalf("recorded %+v", rec.got)
	}
	if put := rec.got[0]; put.op != "put" || put.kind != "secrets" || put.id != "vault/1" || put.value["uri"] != "http://vault:8200" {
		t.Fatalf("put: %+v", put)
	}
	if del := rec.got[1]; del.op != "delete" || del.kind != "secrets" || del.id != "vault/1" {
		t.Fatalf("delete: %+v", del)
	}
}

func TestFailedWritesAreNotRecorded(t *testing.T) {
	c, rec, _ := newRecordingClient(t)
	if _, err := c.CreateWithID(context.Background(), "routes", "r1", json.RawMessage(`{"fail":true}`)); err == nil {
		t.Fatal("expected the APISIX error")
	}
	if len(rec.got) != 0 {
		t.Fatalf("recorded %+v", rec.got)
	}
}

func TestARecordingFailureDoesNotFailTheWrite(t *testing.T) {
	c, rec, _ := newRecordingClient(t)
	rec.fail = true
	if _, err := c.CreateWithID(context.Background(), "routes", "r1", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("write failed because recording did: %v", err)
	}
}

func TestWithoutAnEnvironmentNothingIsRecorded(t *testing.T) {
	c, rec, _ := newRecordingClient(t)
	c.SetRecorder(rec, func(context.Context) (uuid.UUID, bool) { return uuid.Nil, false })
	if _, err := c.CreateWithID(context.Background(), "routes", "r1", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if len(rec.got) != 0 {
		t.Fatalf("recorded %+v", rec.got)
	}
}

func TestCertificateKeysAreRecordedSealed(t *testing.T) {
	c, rec, _ := newRecordingClient(t)
	sealer := sealing.New("config-key")
	c.SetSealer(sealer)
	ctx := context.Background()

	if _, err := c.CreateWithID(ctx, "ssls", "s1",
		json.RawMessage(`{"cert":"CERT","key":"PRIVATE","snis":["a.example.com"]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Patch(ctx, "ssls", "s1", json.RawMessage(`{"snis":["b.example.com"]}`)); err != nil {
		t.Fatal(err)
	}
	for i, got := range rec.got {
		key, _ := got.value["key"].(string)
		plain, err := sealer.Open(key)
		if err != nil || plain != "PRIVATE" {
			t.Fatalf("change %d: key %q (%v)", i, key, err)
		}
	}
	if snis := rec.got[1].value["snis"].([]any); snis[0] != "b.example.com" {
		t.Fatalf("snis %v", snis)
	}
}

func TestCertificateKeysAreNotRecordedWithoutASealer(t *testing.T) {
	c, rec, _ := newRecordingClient(t)
	if _, err := c.CreateWithID(context.Background(), "ssls", "s1",
		json.RawMessage(`{"cert":"CERT","key":"PRIVATE"}`)); err != nil {
		t.Fatal(err)
	}
	if _, has := rec.got[0].value["key"]; has {
		t.Fatalf("recorded %v", rec.got[0].value)
	}
}

func TestSecretManagerCredentialsAreRecordedSealed(t *testing.T) {
	c, rec, _ := newRecordingClient(t)
	sealer := sealing.New("config-key")
	c.SetSealer(sealer)
	if _, err := c.CreateWithID(context.Background(), "secrets/vault", "1",
		json.RawMessage(`{"uri":"http://vault:8200","prefix":"kv","token":"hvs.PLAIN"}`)); err != nil {
		t.Fatal(err)
	}
	token, _ := rec.got[0].value["token"].(string)
	if plain, err := sealer.Open(token); err != nil || plain != "hvs.PLAIN" {
		t.Fatalf("recorded token %q (%v)", token, err)
	}
	if rec.got[0].value["uri"] != "http://vault:8200" {
		t.Fatalf("recorded %v", rec.got[0].value)
	}
}
