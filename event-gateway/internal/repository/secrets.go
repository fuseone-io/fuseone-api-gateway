// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"fmt"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/sealing"
)

// SetSealer opens the connection credentials the backend sealed with
// GATEWAY_CONFIG_KEY. Without it, a connection with sealed credentials
// cannot be used (StreamConnection.SealErr).
func (r *EventApiRepository) SetSealer(s *sealing.Sealer) { r.sealer = s }

// SetSealer configures how GetSubscriptionByID opens signing secrets.
// If a secret cannot be opened, the sender leaves the delivery pending.
func (r *WebhookRepository) SetSealer(s *sealing.Sealer) { r.sealer = s }

// open returns v opened when it is sealed, and v itself when it is in
// clear (recorded before the backend sealed it).
func open(s *sealing.Sealer, field, v string) (string, error) {
	if !sealing.IsSealed(v) {
		return v, nil
	}
	if s == nil {
		return "", fmt.Errorf("%s is sealed and GATEWAY_CONFIG_KEY is not set", field)
	}
	plain, err := s.Open(v)
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	return plain, nil
}

// openConnection opens a connection's credentials. On failure it leaves
// them all out and records why.
func openConnection(s *sealing.Sealer, c *model.StreamConnection) {
	ptrs := map[string]*string{
		"sasl_password": c.SASLPassword, "nats_token": c.NATSToken,
		"nats_nkey_seed": c.NATSNKeySeed, "nats_credentials": c.NATSCredentials,
		"tls_client_key": &c.TLSClientKey,
	}
	for field, p := range ptrs {
		if p == nil {
			continue
		}
		plain, err := open(s, "connection "+c.ID.String()+" "+field, *p)
		if err != nil {
			c.SASLPassword, c.NATSToken, c.NATSNKeySeed, c.NATSCredentials = nil, nil, nil, nil
			c.TLSClientKey = ""
			c.SealErr = err
			return
		}
		*p = plain
	}
}
