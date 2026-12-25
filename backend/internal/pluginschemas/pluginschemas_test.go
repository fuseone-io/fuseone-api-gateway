// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package pluginschemas

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// The embedded artifact is the one the gateway's build writes
// (gateway/schemas/plugins.json): `make plugin-schemas` copies it.
func TestTheEmbeddedArtifactIsTheGateways(t *testing.T) {
	src, err := os.ReadFile("../../../gateway/schemas/plugins.json")
	if err != nil {
		t.Skipf("gateway source not found: %v", err)
	}
	if !bytes.Equal(src, raw) {
		t.Fatal("internal/pluginschemas/fuseone-gw.json is stale: run `make plugin-schemas`")
	}
}

func TestSchemasByName(t *testing.T) {
	if Format() != 1 {
		t.Fatalf("format %d", Format())
	}
	s, ok := Schema("cors")
	if !ok {
		t.Fatal("no cors")
	}
	var v struct {
		Type       string                     `json:"type"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(s, &v); err != nil || v.Type != "object" || v.Properties["allow_origins"] == nil {
		t.Fatalf("cors: %v %s", err, s)
	}
	if _, ok := Schema("no-such-plugin"); ok {
		t.Fatal("unknown plugin has a schema")
	}
	names := Names()
	if len(names) == 0 {
		t.Fatal("no names")
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] >= names[i] {
			t.Fatalf("names not sorted: %v", names)
		}
	}
}
