// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"time"

	"github.com/google/uuid"
)

// KafkaConnection represents a stream connection configuration (Kafka or NATS).
type KafkaConnection struct {
	ID               uuid.UUID  `json:"id"`
	Name             string     `json:"name"`
	Description      string     `json:"description"`
	ConnectionType   string     `json:"connection_type"` // "kafka" | "nats"
	IsActive         bool       `json:"is_active"`
	CreatedBy        *uuid.UUID `json:"created_by"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`

	// Kafka fields
	Brokers          []string `json:"brokers"`
	SecurityProtocol string   `json:"security_protocol"`
	SASLMechanism    *string  `json:"sasl_mechanism"`
	SASLUsername     *string  `json:"sasl_username"`
	SASLPassword     *string  `json:"-"`

	// NATS fields
	NATSURLs        []string `json:"nats_urls"`
	NATSToken       *string  `json:"-"`
	NATSNKeySeed    *string  `json:"-"`
	NATSCredentials *string  `json:"-"`
	NATSJetStream   bool     `json:"nats_jetstream"`
	NATSTLS         bool     `json:"nats_tls"`
	// NATSStream sets up the JetStream streams the Event Gateway creates;
	// nil keeps the defaults.
	NATSStream *NATSStreamSettings `json:"nats_stream"`

	// TLS (Kafka SSL and SASL_SSL, NATS): a CA bundle that replaces the
	// system's roots, and a client certificate, in PEM. The key is
	// write-only: answers say whether there is one.
	TLSCACert       *string `json:"tls_ca_cert"`
	TLSClientCert   *string `json:"tls_client_cert"`
	TLSClientKey    *string `json:"-"`
	HasTLSClientKey bool    `json:"has_tls_client_key"`

	// The credentials are write-only too, and stored sealed with
	// GATEWAY_CONFIG_KEY when it is set: answers say which are set.
	SASLPasswordSet    bool `json:"sasl_password_set"`
	NATSTokenSet       bool `json:"nats_token_set"`
	NATSNKeySeedSet    bool `json:"nats_nkey_seed_set"`
	NATSCredentialsSet bool `json:"nats_credentials_set"`
}

// SetSecretFlags records which secrets are set, for the answers.
func (c *KafkaConnection) SetSecretFlags() {
	set := func(v *string) bool { return v != nil && *v != "" }
	c.SASLPasswordSet = set(c.SASLPassword)
	c.NATSTokenSet = set(c.NATSToken)
	c.NATSNKeySeedSet = set(c.NATSNKeySeed)
	c.NATSCredentialsSet = set(c.NATSCredentials)
	c.HasTLSClientKey = set(c.TLSClientKey)
}

// NATSStreamSettings configures the JetStream streams the Event Gateway
// creates. An existing stream is used as it is.
type NATSStreamSettings struct {
	Retention     string `json:"retention"`       // limits | interest
	Storage       string `json:"storage"`         // file | memory
	Replicas      int    `json:"replicas"`        // 1 to 5
	MaxAgeSeconds int64  `json:"max_age_seconds"` // 0: no age limit
}

// ValidSecurityProtocols defines supported Kafka security protocols.
var ValidSecurityProtocols = map[string]bool{
	"PLAINTEXT":      true,
	"SSL":            true,
	"SASL_PLAINTEXT": true,
	"SASL_SSL":       true,
}

// ValidSASLMechanisms defines supported SASL mechanisms.
var ValidSASLMechanisms = map[string]bool{
	"PLAIN":         true,
	"SCRAM-SHA-256": true,
	"SCRAM-SHA-512": true,
}

// ValidConnectionTypes defines supported stream provider types.
var ValidConnectionTypes = map[string]bool{
	"kafka": true,
	"nats":  true,
}
