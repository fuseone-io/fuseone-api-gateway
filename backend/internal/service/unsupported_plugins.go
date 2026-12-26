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

// refuseUnsupportedPlugins fails on the first enabled policy of definition
// whose plugin is not one of FuseoneGatewayPlugins.
func refuseUnsupportedPlugins(definition json.RawMessage) error {
	var def struct {
		Flows []struct {
			Name     string `json:"name"`
			Policies []struct {
				Name    string `json:"name"`
				Enabled bool   `json:"enabled"`
			} `json:"policies"`
		} `json:"flows"`
	}
	if err := json.Unmarshal(definition, &def); err != nil {
		return fmt.Errorf("parsing definition: %w", err)
	}
	for _, f := range def.Flows {
		for _, p := range f.Policies {
			if p.Enabled && !slices.Contains(FuseoneGatewayPlugins, p.Name) {
				return fmt.Errorf("flow %q: %w: %s; remove or disable the policy", f.Name, ErrUnsupportedPlugin, p.Name)
			}
		}
	}
	return nil
}
