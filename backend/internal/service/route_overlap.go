// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
)

// The gateway's router picks one route per call: an exact URI first, then
// the longest prefix, then the highest priority. Two routes overlap when
// some call could match both: whichever the router picks, the other one's
// configuration can be what serves it. Priority, vars and remote addresses
// only choose among routes that match, or narrow them, so an overlap is
// decided without them: where it is unsure, two routes overlap.

// pathKey is what the router looks a URI up by: the whole URI, or its part
// before the first ':' or '*' (a parameter, or a prefix). A ':' is taken as
// a parameter whether or not the gateway reads it so.
type pathKey struct {
	lit   string
	exact bool
}

func pathKeyOf(uri string) pathKey {
	if i := strings.IndexAny(uri, ":*"); i >= 0 {
		return pathKey{lit: uri[:i]}
	}
	return pathKey{lit: uri, exact: true}
}

// routeShape is what selects a route: its paths, and its hosts and methods
// (none: any).
type routeShape struct {
	id      string
	paths   []pathKey
	hosts   []string
	methods []string
}

// shapeOf reads r as the router does: a route without hosts of its own
// serves its service's; one without a path, any path.
func shapeOf(r adhesionRoute, services map[string]json.RawMessage) routeShape {
	s := routeShape{id: r.ID}
	for _, u := range r.uris() {
		s.paths = append(s.paths, pathKeyOf(u))
	}
	if len(s.paths) == 0 {
		s.paths = []pathKey{{}}
	}
	hosts := r.hosts()
	if len(hosts) == 0 && r.ServiceID != "" {
		var svc struct {
			Host  string   `json:"host"`
			Hosts []string `json:"hosts"`
		}
		if json.Unmarshal(services[r.ServiceID], &svc) == nil {
			hosts = svc.Hosts
			if len(hosts) == 0 && svc.Host != "" {
				hosts = []string{svc.Host}
			}
		}
	}
	for _, h := range hosts {
		s.hosts = append(s.hosts, strings.ToLower(h))
	}
	for _, m := range r.Methods {
		s.methods = append(s.methods, strings.ToUpper(m))
	}
	return s
}

// pathsMeet: some path matches both keys.
func pathsMeet(a, b pathKey) bool {
	switch {
	case a.exact && b.exact:
		return a.lit == b.lit
	case a.exact:
		return strings.HasPrefix(a.lit, b.lit)
	case b.exact:
		return strings.HasPrefix(b.lit, a.lit)
	}
	return strings.HasPrefix(a.lit, b.lit) || strings.HasPrefix(b.lit, a.lit)
}

// selectorsMeet: some host and method match both routes.
func selectorsMeet(a, b routeShape) bool {
	return overlap(a.hosts, b.hosts, hostMatches) && overlap(a.methods, b.methods, strings.EqualFold)
}

// overlapIndex finds, among many routes, those whose paths can meet a key,
// without going through each of them.
type overlapIndex struct {
	shapes []routeShape
	// routes by the literal of a prefix key
	prefixes map[string][]int
	// every key's literal, sorted, with its route
	sorted []indexed
}

type indexed struct {
	lit   string
	route int
}

func newOverlapIndex(shapes []routeShape) *overlapIndex {
	x := &overlapIndex{shapes: shapes, prefixes: map[string][]int{}}
	for i, s := range shapes {
		for _, k := range s.paths {
			if !k.exact {
				x.prefixes[k.lit] = append(x.prefixes[k.lit], i)
			}
			x.sorted = append(x.sorted, indexed{k.lit, i})
		}
	}
	sort.Slice(x.sorted, func(a, b int) bool { return x.sorted[a].lit < x.sorted[b].lit })
	return x
}

// meeting lists, once each and in order, the routes that overlap s.
func (x *overlapIndex) meeting(s routeShape) []int {
	var out []int
	seen := map[int]bool{}
	take := func(i int) {
		if !seen[i] && selectorsMeet(s, x.shapes[i]) {
			seen[i] = true
			out = append(out, i)
		}
	}
	for _, k := range s.paths {
		// a prefix of another route that the key starts with
		for n := 0; n <= len(k.lit); n++ {
			for _, i := range x.prefixes[k.lit[:n]] {
				take(i)
			}
		}
		// a key, of either sort, that starts with the key's prefix
		if !k.exact {
			from := sort.Search(len(x.sorted), func(i int) bool { return x.sorted[i].lit >= k.lit })
			for _, e := range x.sorted[from:] {
				if !strings.HasPrefix(e.lit, k.lit) {
					break
				}
				take(e.route)
			}
		} else {
			from := sort.Search(len(x.sorted), func(i int) bool { return x.sorted[i].lit >= k.lit })
			for _, e := range x.sorted[from:] {
				if e.lit != k.lit {
					break
				}
				if slices.Contains(x.shapes[e.route].paths, k) {
					take(e.route)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}
