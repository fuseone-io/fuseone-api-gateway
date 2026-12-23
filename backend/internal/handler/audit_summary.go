// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/fuseone/api-gateway/internal/service"
)

// auditNames are the fields an audit entry repeats: they say which resource
// changed and where it applies. Values outside this list (certificate keys,
// plugin settings, credentials, upstream TLS) are never recorded.
var auditNames = []string{
	"id", "name", "username", "type", "status", "priority", "stage",
	"uri", "uris", "host", "hosts", "methods", "sni", "snis",
	"service_id", "upstream_id", "plugin_config_id", "group_id",
}

// auditSummary is what the audit log keeps of a resource sent to the
// gateway: the fields it carries, the names of its plugins, and the
// identifying values of auditNames. Not an object: {}.
func auditSummary(body []byte) string {
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil || obj == nil {
		return "{}"
	}
	fields := make([]string, 0, len(obj))
	for k := range obj {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	out := map[string]any{"fields": fields}
	for _, k := range auditNames {
		if v, ok := plainValue(obj[k]); ok {
			out[k] = v
		}
	}
	if plugins, ok := obj["plugins"].(map[string]any); ok {
		names := make([]string, 0, len(plugins))
		for name := range plugins {
			names = append(names, name)
		}
		sort.Strings(names)
		out["plugins"] = names
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// plainValue keeps strings, numbers, booleans and lists of strings.
func plainValue(v any) (any, bool) {
	switch v := v.(type) {
	case string, float64, bool:
		return v, true
	case []any:
		for _, item := range v {
			if _, ok := item.(string); !ok {
				return nil, false
			}
		}
		return v, true
	}
	return nil, false
}

// auditError says what went wrong without repeating the error's text: the
// gateway may echo back the values it refused, and a store error may carry
// them too.
func auditError(err error) string {
	var refused *service.GatewayError
	if errors.As(err, &refused) {
		return fmt.Sprintf("gateway refused the request (HTTP %d)", refused.Status)
	}
	return "request failed"
}
