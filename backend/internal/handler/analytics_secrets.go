// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/fuseone/api-gateway/internal/sealing"
)

// errNoSealer refuses a credential that would be stored in the clear.
var errNoSealer = errors.New("backend credentials are kept sealed: set GATEWAY_CONFIG_KEY on the gateway-api")

// credential is one secret of a backend's connection, with the connection
// it belongs to: a secret left empty on the same connection keeps the
// stored one.
type credential struct {
	value *string
	conn  string
	// another way to authenticate was chosen: the stored one is not kept
	replaced bool
}

func (b *BackendConfig) credentials() []credential {
	if b == nil {
		return nil
	}
	var out []credential
	if ch := b.ClickHouse; ch != nil {
		out = append(out, credential{value: &ch.Password, conn: "clickhouse|" + ch.Addr + "|" + ch.User})
	}
	if es := b.Elasticsearch; es != nil {
		addrs := strings.Join(es.Addresses, ",")
		// a user and password, or an API key (which the client prefers):
		// giving one drops the other
		out = append(out,
			credential{value: &es.Password, conn: "elasticsearch|" + addrs + "|" + es.Username, replaced: es.APIKey != ""},
			credential{value: &es.APIKey, conn: "elasticsearch-key|" + addrs, replaced: es.Username != "" || es.Password != ""})
	}
	if p := b.Prometheus; p != nil {
		out = append(out, credential{value: &p.Password, conn: "prometheus|" + p.URL + "|" + p.Username})
	}
	return out
}

// copyConfig is a deep copy of b (nil for nil).
func copyConfig(b *BackendConfig) *BackendConfig {
	if b == nil {
		return nil
	}
	data, _ := json.Marshal(b)
	var c BackendConfig
	_ = json.Unmarshal(data, &c)
	return &c
}

// keepStored fills the secrets b leaves empty from stored (as stored:
// sealed, or clear from before sealing) on the same connection.
func keepStored(b, stored *BackendConfig) {
	kept := map[string]string{}
	for _, c := range stored.credentials() {
		if *c.value != "" {
			kept[c.conn] = *c.value
		}
	}
	for _, c := range b.credentials() {
		if *c.value == "" && !c.replaced {
			*c.value = kept[c.conn]
		}
	}
}

// sealConfig is b with its secrets sealed, to store.
func sealConfig(s *sealing.Sealer, b *BackendConfig) (*BackendConfig, error) {
	out := copyConfig(b)
	for _, c := range out.credentials() {
		if *c.value == "" || sealing.IsSealed(*c.value) {
			continue
		}
		if s == nil {
			return nil, errNoSealer
		}
		sealed, err := s.Seal(*c.value)
		if err != nil {
			return nil, err
		}
		*c.value = sealed
	}
	return out, nil
}

// openConfig is b with its sealed secrets opened, to connect with; a
// secret stored in the clear (from before sealing) is taken as it is.
func openConfig(s *sealing.Sealer, b *BackendConfig) (*BackendConfig, error) {
	out := copyConfig(b)
	for _, c := range out.credentials() {
		if !sealing.IsSealed(*c.value) {
			continue
		}
		if s == nil {
			return nil, errors.New("a backend credential is sealed: GATEWAY_CONFIG_KEY is needed to open it")
		}
		plain, err := s.Open(*c.value)
		if err != nil {
			return nil, err
		}
		*c.value = plain
	}
	return out, nil
}

// secretKeys are the settings' fields never answered: <name>_set says
// whether one is set.
var secretKeys = map[string]bool{"password": true, "api_key": true}

// withoutSecrets is a setting's JSON as it is answered: secretKeys taken
// out at any depth, with <name>_set beside them.
func withoutSecrets(raw json.RawMessage) json.RawMessage {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, val := range t {
				if secretKeys[k] {
					s, _ := val.(string)
					t[k+"_set"] = s != ""
					delete(t, k)
					continue
				}
				walk(val)
			}
		case []any:
			for _, item := range t {
				walk(item)
			}
		}
	}
	walk(v)
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}
