// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import "testing"

func TestEnvironmentEngine(t *testing.T) {
	for _, c := range []struct {
		engine, adminURL, want, err string
	}{
		{"", "http://apisix:9180", "apisix", ""},
		{"apisix", "http://apisix:9180", "apisix", ""},
		{"apisix", "", "", "admin_url is required for an environment on APISIX"},
		{"", "", "", "admin_url is required for an environment on APISIX"},
		{"fuseone-gw", "", "fuseone-gw", ""},
		{"fuseone-gw", "http://apisix:9180", "fuseone-gw", ""},
		{"nginx", "x", "", "engine must be apisix or fuseone-gw"},
	} {
		got, err := environmentEngine(c.engine, c.adminURL)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if got != c.want || msg != c.err {
			t.Errorf("%q %q: got %q %q, want %q %q", c.engine, c.adminURL, got, msg, c.want, c.err)
		}
	}
}
