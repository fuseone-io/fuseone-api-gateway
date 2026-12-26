// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package testadmin stands an Admin API in for tests: the gateway-api's
// clients answer from the gateway store, and a test that fakes the Admin
// API (an httptest server) hands one of these to
// service.NewAPISIXClientWith.
package testadmin

import (
	"net/http"
	"net/url"
	"strings"
)

// Transport sends Admin API requests (/apisix/admin/...) to adminURL and
// Control API ones (/v1/...) to controlURL, keeping their path and query.
// An empty controlURL is adminURL.
func Transport(adminURL, controlURL string) http.RoundTripper {
	if controlURL == "" {
		controlURL = adminURL
	}
	return transport{admin: adminURL, control: controlURL}
}

type transport struct{ admin, control string }

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.admin
	if strings.HasPrefix(req.URL.Path, "/v1/") {
		base = t.control
	}
	to, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = to.Scheme, to.Host
	out.URL.Path = strings.TrimSuffix(to.Path, "/") + req.URL.Path
	out.Host = to.Host
	out.RequestURI = ""
	return http.DefaultTransport.RoundTrip(out)
}
