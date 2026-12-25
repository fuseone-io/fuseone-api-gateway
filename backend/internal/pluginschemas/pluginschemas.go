// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package pluginschemas holds the JSON Schemas of the FuseOne Gateway's
// plugins, as its build derives them (gateway/schemas/plugins.json, copied
// here by `make plugin-schemas`): the console's forms and editor get them
// with every data plane offline.
package pluginschemas

import (
	_ "embed"
	"encoding/json"
	"sort"
)

//go:embed fuseone-gw.json
var raw []byte

type artifact struct {
	Format  int                        `json:"format"`
	Plugins map[string]json.RawMessage `json:"plugins"`
}

var parsed = func() artifact {
	var a artifact
	if err := json.Unmarshal(raw, &a); err != nil {
		panic("pluginschemas: the embedded artifact is not JSON: " + err.Error())
	}
	return a
}()

// Format is the artifact's format.
func Format() int { return parsed.Format }

// Schema is the plugin's JSON Schema.
func Schema(name string) (json.RawMessage, bool) {
	s, ok := parsed.Plugins[name]
	return s, ok
}

// Names are the plugins with a schema, sorted.
func Names() []string {
	names := make([]string, 0, len(parsed.Plugins))
	for n := range parsed.Plugins {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
