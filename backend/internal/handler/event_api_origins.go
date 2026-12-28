// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// maxWebSocketOrigins bounds the origins an Event API may list.
const maxWebSocketOrigins = 32

// dnsName is a host name in ASCII: labels of letters, digits and inner
// hyphens. Browsers send internationalized names in punycode.
var dnsName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// normalizeWebSocketOrigins returns the origins as browsers send them in
// the Origin header (scheme://host[:port], lower case, without the
// scheme's default port), without duplicates, or the first one that is
// not an origin. The Event Gateway compares them as strings.
func normalizeWebSocketOrigins(in []string) ([]string, error) {
	if len(in) > maxWebSocketOrigins {
		return nil, fmt.Errorf("websocket_allowed_origins takes at most %d origins", maxWebSocketOrigins)
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		o, err := normalizeOrigin(raw)
		if err != nil {
			return nil, fmt.Errorf("websocket_allowed_origins: %q %v", raw, err)
		}
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	return out, nil
}

func normalizeOrigin(raw string) (string, error) {
	const want = "is not an origin: use scheme://host[:port], for example https://app.example.com"
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || u.Host == "" {
		return "", fmt.Errorf("%s", want)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("must use http or https")
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return "", fmt.Errorf("%s", want)
		}
		host = "[" + ip.String() + "]"
	} else if len(host) > 253 || !dnsName.MatchString(host) {
		return "", fmt.Errorf("has an invalid host: list each origin, without wildcards, with an ASCII (punycode) name")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("has an invalid port")
		}
		if (scheme == "http" && n != 80) || (scheme == "https" && n != 443) {
			return scheme + "://" + net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(n)), nil
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("has an invalid port")
	}
	return scheme + "://" + host, nil
}
