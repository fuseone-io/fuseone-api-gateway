// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

// listKind is the gateway resource kind of lists.
const listKind = "lists"

// listMaxItems is the most entries one list holds.
const listMaxItems = 100000

// listMaxValue is the longest a string entry is, in bytes.
const listMaxValue = 512

// NewListHandler manages lists: named sets of IP addresses and ranges,
// country codes or strings that policies name with "$list://<id>" where
// they take a list of values (gateway/src/lists.rs).
func NewListHandler(store FlowStore, envOf func(context.Context, uuid.UUID) (uuid.UUID, error), audit Auditor) *GatewayOnlyHandler {
	return &GatewayOnlyHandler{store: store, envOf: envOf, audit: audit,
		kind: listKind, noun: "list", validate: validateList, inUse: listInUse}
}

type listItem struct {
	Value   string `json:"value"`
	Comment string `json:"comment,omitempty"`
}

type namedList struct {
	ID    string     `json:"id"`
	Name  string     `json:"name,omitempty"`
	Desc  string     `json:"desc,omitempty"`
	Kind  string     `json:"kind"`
	Items []listItem `json:"items"`
}

// validateList checks a list as fuseone-gw reads it
// (gateway/tests/contract/lists.json); it returns it with its id set and
// its values trimmed.
func validateList(id string, body []byte) (json.RawMessage, error) {
	if !flowID.MatchString(id) {
		return nil, fmt.Errorf("id must be 1-64 letters, digits, '.', '_' or '-'")
	}
	var l namedList
	if err := json.Unmarshal(body, &l); err != nil {
		return nil, fmt.Errorf("a list is {kind, items: [{value, comment}]}: %v", err)
	}
	if l.Items == nil {
		l.Items = []listItem{}
	}
	if len(l.Items) > listMaxItems {
		return nil, fmt.Errorf("a list holds at most %d entries", listMaxItems)
	}
	var check func(string) bool
	switch l.Kind {
	case "ip":
		check = listIP
	case "country":
		check = func(v string) bool {
			return len(v) == 2 && v[0] >= 'A' && v[0] <= 'Z' && v[1] >= 'A' && v[1] <= 'Z'
		}
	case "string":
		check = func(v string) bool { return v != "" && len(v) <= listMaxValue }
	default:
		return nil, fmt.Errorf(`kind must be "ip", "country" or "string"`)
	}
	for i := range l.Items {
		l.Items[i].Value = strings.TrimSpace(l.Items[i].Value)
		if !check(l.Items[i].Value) {
			return nil, fmt.Errorf("entry %d: %q is not a valid %s entry", i+1, l.Items[i].Value, l.Kind)
		}
	}
	l.ID = id
	return json.Marshal(l)
}

// listIP is an address or a CIDR range, without a zone (as fuseone-gw's
// IpMatcher reads them).
func listIP(v string) bool {
	if strings.Contains(v, "/") {
		_, err := netip.ParsePrefix(v)
		return err == nil
	}
	a, err := netip.ParseAddr(v)
	return err == nil && a.Zone() == ""
}

// listInUse names a resource that refers to the list, if any: fuseone-gw
// would refuse its policies.
func listInUse(list repository.Lister, id string) (string, error) {

	for _, kind := range append(append([]string{}, repository.ConfigKinds...), platformFlowKind) {
		values, err := list(kind)
		if err != nil {
			return "", err
		}
		for _, raw := range values {
			if !bytes.Contains(raw, []byte(service.ListPrefix)) || !slices.Contains(service.ListReferences(raw), id) {
				continue
			}
			var r struct {
				ID       string `json:"id"`
				Username string `json:"username"`
			}
			_ = json.Unmarshal(raw, &r)
			name := r.ID
			if name == "" {
				name = r.Username
			}
			return fmt.Sprintf("%s %s refers to this list", resourceNoun(kind), name), nil
		}
	}
	return "", nil
}

// resourceNoun names one resource of a kind: "route" for routes.
func resourceNoun(kind string) string {
	switch kind {
	case platformFlowKind:
		return "platform flow"
	case "global_rules":
		return "global rule"
	case "plugin_configs":
		return "plugin config"
	case "consumer_groups":
		return "consumer group"
	case "stream_routes":
		return "stream route"
	}
	return strings.TrimSuffix(kind, "s")
}
