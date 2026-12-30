// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// The control plane image declares, token by token, that it filters what
// each stream gets by the capabilities the data plane announces.
func TestTheControlPlaneImageDeclaresTheBindingFilter(t *testing.T) {
	b, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	var stage []string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "FROM ") {
			if stage != nil {
				break
			}
			if strings.HasSuffix(line, " AS control-plane") {
				stage = []string{}
			}
			continue
		}
		if stage != nil {
			stage = append(stage, line)
		}
	}
	if stage == nil {
		t.Fatal("no control-plane stage")
	}
	var label string
	for _, line := range stage {
		if v, ok := strings.CutPrefix(line, "LABEL io.fuseone.cp.capabilities="); ok {
			label = strings.Trim(v, `"`)
		}
	}
	if got, want := strings.Split(label, " "), []string{"consumer-service-binding-filter"}; !slices.Equal(got, want) {
		t.Fatalf("control-plane stage capabilities = %q, want %q", got, want)
	}
	// What each running instance records of itself is what its image says.
	if got := strings.Split(label, " "); !slices.Equal(got, Capabilities) {
		t.Fatalf("instances record %q, the image declares %q", Capabilities, got)
	}
}
