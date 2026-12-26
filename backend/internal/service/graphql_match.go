// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrGraphQLMatchUnsupported refuses a deployment whose flows match on
// GraphQL operations, which the gateway cannot evaluate yet (#115).
var ErrGraphQLMatchUnsupported = errors.New("GraphQL operation matching is not supported by the gateway yet")

// graphqlMatch is a flow entrypoint's GraphQL filter, as the editor saves it.
type graphqlMatch struct {
	Operation  string   `json:"operation"`
	Name       string   `json:"name"`
	RootFields []string `json:"root_fields"`
}

func (m graphqlMatch) set() bool {
	if m.Operation != "" || m.Name != "" {
		return true
	}
	for _, f := range m.RootFields {
		if f != "" {
			return true
		}
	}
	return false
}

// refuseGraphQLMatch fails on the first flow of definition with a GraphQL
// filter. The deployer published such a flow as a route on its HTTP path and
// methods alone, which took every operation: a flow meant for queries also
// took mutations, past the policies of the flow meant for them.
func refuseGraphQLMatch(definition json.RawMessage) error {
	var def struct {
		Flows []struct {
			Name       string `json:"name"`
			Entrypoint struct {
				GraphQL json.RawMessage `json:"graphql"`
			} `json:"entrypoint"`
		} `json:"flows"`
	}
	if err := json.Unmarshal(definition, &def); err != nil {
		return fmt.Errorf("parsing definition: %w", err)
	}
	for _, f := range def.Flows {
		raw := f.Entrypoint.GraphQL
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var m graphqlMatch
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("flow %q: %w: unreadable filter: %v", f.Name, ErrGraphQLMatchUnsupported, err)
		}
		if m.set() {
			return fmt.Errorf("flow %q: %w; remove the filter, or give the operations their own paths", f.Name, ErrGraphQLMatchUnsupported)
		}
	}
	return nil
}
