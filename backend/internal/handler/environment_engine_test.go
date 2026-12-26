// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import "testing"

// fuseone-gw is the only engine: an environment needs no Admin API, and
// apisix is refused (move such an environment on the previous release).
func TestEnvironmentEngine(t *testing.T) {
	for _, c := range []struct {
		engine, want, err string
	}{
		{"", "fuseone-gw", ""},
		{"fuseone-gw", "fuseone-gw", ""},
		{"apisix", "", "engine must be fuseone-gw"},
		{"nginx", "", "engine must be fuseone-gw"},
	} {
		got, err := environmentEngine(c.engine)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if got != c.want || msg != c.err {
			t.Errorf("%q: got %q %q, want %q %q", c.engine, got, msg, c.want, c.err)
		}
	}
}
