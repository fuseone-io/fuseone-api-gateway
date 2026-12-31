// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// ErrUnsupportedPlugin refuses a deployment with an enabled policy whose
// plugin fuseone-gw does not run: such a route answers 503 to every request
// (#117).
var ErrUnsupportedPlugin = errors.New("plugin not supported by the gateway")

// Match gateway/src/engine.rs: build_chain_with skips a plugin before it
// looks up the implementation only for the exact boolean _meta.disable=true.
func unsupportedActivePlugin(name string, config any) bool {
	if slices.Contains(FuseoneGatewayPlugins, name) {
		return false
	}
	obj, _ := config.(map[string]any)
	meta, _ := obj["_meta"].(map[string]any)
	disabled, _ := meta["disable"].(bool)
	return !disabled
}

// Validate the definition selected for deployment, including legacy snapshots.
func refuseUnsupportedPlugins(definition json.RawMessage) error {
	var def struct {
		Flows []struct {
			Name     string `json:"name"`
			Policies []struct {
				Name    string `json:"name"`
				Enabled bool   `json:"enabled"`
				Config  any    `json:"config"`
			} `json:"policies"`
		} `json:"flows"`
	}
	if err := json.Unmarshal(definition, &def); err != nil {
		return fmt.Errorf("%w: %w", ErrDefinitionShape, err)
	}
	for _, f := range def.Flows {
		for _, p := range f.Policies {
			if p.Enabled && unsupportedActivePlugin(p.Name, p.Config) {
				return fmt.Errorf("flow %q: %w: %s; remove or disable the policy", f.Name, ErrUnsupportedPlugin, p.Name)
			}
		}
	}
	return nil
}
