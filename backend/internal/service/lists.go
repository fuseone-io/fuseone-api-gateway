// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/fuseone/api-gateway/internal/repository"
)

// ListPrefix starts a reference to a list: an array item "$list://<id>"
// stands for the list's values (gateway/src/lists.rs).
const ListPrefix = "$list://"

// ListReferences are the ids of the lists a resource refers to, each once,
// in the order they first appear.
func ListReferences(value json.RawMessage) []string {
	var resource struct {
		Plugins map[string]any `json:"plugins"`
	}
	if json.Unmarshal(value, &resource) != nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	var walk func(any, bool)
	walk = func(v any, inArray bool) {
		switch x := v.(type) {
		case map[string]any:
			for _, item := range x {
				walk(item, false)
			}
		case []any:
			for _, item := range x {
				walk(item, true)
			}
		case string:
			if id, ok := strings.CutPrefix(x, ListPrefix); ok && inArray && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	walk(resource.Plugins, false)
	return out
}

// listsExist refuses a resource referring to a list that is not there:
// fuseone-gw would refuse its policies.
func listsExist(value json.RawMessage, store repository.Reader) error {
	for _, id := range ListReferences(value) {
		_, found, err := store.Get("lists", id)
		if err != nil {
			return err
		}
		if !found {
			return refuse(http.StatusBadRequest, "list %s does not exist", id)
		}
	}
	return nil
}
