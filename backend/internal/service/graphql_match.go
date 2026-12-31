// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrGraphQLMatchInvalid refuses a deployment with a flow whose GraphQL
// filter the gateway cannot apply. Published without it, the flow's route
// would take every operation on its path.
var ErrGraphQLMatchInvalid = errors.New("invalid GraphQL filter")

// graphqlName is a GraphQL Name, as operation names and fields are written.
var graphqlName = regexp.MustCompile(`^[_A-Za-z][_0-9A-Za-z]*$`)

// graphqlMatch contains the normalized conditions to publish.
type graphqlMatch struct {
	Operation  string
	Name       string
	RootFields []string
}

// readGraphQLMatch reads and checks a flow's filter, nil when it sets
// nothing. Blank root fields are dropped, as the editor leaves them.
func readGraphQLMatch(raw json.RawMessage) (*graphqlMatch, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	// Struct decoding matches JSON names case-insensitively, even with
	// DisallowUnknownFields. A later "operation" could erase "Operation".
	// Read only the exact keys the flow editor writes.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("unreadable filter: %v", err)
	}
	var m graphqlMatch
	var roots []*string
	for key, value := range fields {
		var dst any
		switch key {
		case "operation":
			dst = &m.Operation
		case "name":
			dst = &m.Name
		case "root_fields":
			dst = &roots
		default:
			return nil, fmt.Errorf("unreadable filter: unknown field %q", key)
		}
		if err := json.Unmarshal(value, dst); err != nil {
			return nil, fmt.Errorf("unreadable filter: %s: %v", key, err)
		}
	}
	m.Operation = strings.TrimSpace(m.Operation)
	m.Name = strings.TrimSpace(m.Name)
	for i, f := range roots {
		if f == nil {
			return nil, fmt.Errorf("root_fields[%d] must be a string", i)
		}
		if name := strings.TrimSpace(*f); name != "" {
			m.RootFields = append(m.RootFields, name)
		}
	}
	switch m.Operation {
	case "", "query", "mutation":
	case "subscription":
		return nil, errors.New("subscription operations cannot be matched: the gateway matches query and mutation operations")
	default:
		return nil, fmt.Errorf("operation %q is not query or mutation", m.Operation)
	}
	if m.Name != "" && !graphqlName.MatchString(m.Name) {
		return nil, fmt.Errorf("operation name %q is not a GraphQL name", m.Name)
	}
	for _, f := range m.RootFields {
		if !graphqlName.MatchString(f) {
			return nil, fmt.Errorf("root field %q is not a GraphQL name", f)
		}
	}
	if m.Operation == "" && m.Name == "" && len(m.RootFields) == 0 {
		return nil, nil
	}
	return &m, nil
}

// vars are the route conditions for the filter, on the variables the
// gateway reads from the request's operation: its kind, its name, and root
// fields all among those listed.
func (m *graphqlMatch) vars() [][]interface{} {
	var vars [][]interface{}
	if m.Operation != "" {
		vars = append(vars, []interface{}{"graphql_operation", "==", m.Operation})
	}
	if m.Name != "" {
		vars = append(vars, []interface{}{"graphql_name", "==", m.Name})
	}
	if len(m.RootFields) > 0 {
		vars = append(vars, []interface{}{"graphql_root_fields", "in", m.RootFields})
	}
	return vars
}

// refuseInvalidGraphQLMatch fails on the first flow of definition whose
// GraphQL filter cannot be applied.
func refuseInvalidGraphQLMatch(definition json.RawMessage) error {
	var def struct {
		Flows []struct {
			Name       string                     `json:"name"`
			Entrypoint map[string]json.RawMessage `json:"entrypoint"`
		} `json:"flows"`
	}
	if err := json.Unmarshal(definition, &def); err != nil {
		return fmt.Errorf("%w: %w", ErrDefinitionShape, err)
	}
	for _, f := range def.Flows {
		// Publication reads the case-sensitive map key "graphql". A struct
		// field here would validate "GraphQL" and then lose it on publication.
		for key := range f.Entrypoint {
			if strings.EqualFold(key, "graphql") && key != "graphql" {
				return fmt.Errorf("flow %q: %w: use graphql instead of %q", f.Name, ErrGraphQLMatchInvalid, key)
			}
		}
		if _, err := readGraphQLMatch(f.Entrypoint["graphql"]); err != nil {
			return fmt.Errorf("flow %q: %w: %v", f.Name, ErrGraphQLMatchInvalid, err)
		}
	}
	return nil
}
