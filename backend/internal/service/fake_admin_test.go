// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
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
