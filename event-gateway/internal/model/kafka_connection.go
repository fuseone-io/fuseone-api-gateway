// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import "github.com/google/uuid"

// StreamConnection is the unified connection model for all stream providers
// (Kafka, NATS, …). It replaces KafkaConnection as the primary connection record.
type StreamConnection struct {
	ID             uuid.UUID `json:"id"`
	ConnectionType string    `json:"connection_type"` // "kafka" | "nats"

	// Kafka fields
	Brokers          []string `json:"brokers,omitempty"`
	SecurityProtocol string   `json:"security_protocol,omitempty"`
	SASLMechanism    *string  `json:"sasl_mechanism,omitempty"`
	SASLUsername     *string  `json:"sasl_username,omitempty"`
	SASLPassword     *string  `json:"sasl_password,omitempty"`

	// NATS fields
	NATSURLs        []string `json:"nats_urls,omitempty"`
	NATSToken       *string  `json:"nats_token,omitempty"`
	NATSNKeySeed    *string  `json:"nats_nkey_seed,omitempty"`
	NATSCredentials *string  `json:"nats_credentials,omitempty"`
	NATSJetStream   bool     `json:"nats_jetstream,omitempty"`
	NATSTLS         bool     `json:"nats_tls,omitempty"`
	// NATSStream sets up the JetStream streams the Event Gateway creates;
	// nil keeps the defaults. An existing stream is used as it is.
	NATSStream *NATSStreamSettings `json:"nats_stream,omitempty"`

	// TLS, for Kafka (SSL, SASL_SSL) and NATS: a CA to verify the
	// servers instead of the system's, and a client certificate (PEM).
	TLSCACert     string `json:"-"`
	TLSClientCert string `json:"-"`
	TLSClientKey  string `json:"-"`

	// SealErr says why the credentials could not be opened: the
	// connection cannot be used, and its credentials are left out.
	SealErr error `json:"-"`
}

// NATSStreamSettings configures a JetStream stream the Event Gateway
// creates for a subject.
type NATSStreamSettings struct {
	Retention     string `json:"retention,omitempty"` // limits (default) | interest
	Storage       string `json:"storage,omitempty"`   // file (default) | memory
	Replicas      int    `json:"replicas,omitempty"`  // 1 to 5, default 1
	MaxAgeSeconds int64  `json:"max_age_seconds"`     // 0 keeps messages without an age limit
}

// KafkaConnection is kept for backward-compat with the kafka package internals.
type KafkaConnection struct {
	ID               uuid.UUID `json:"id"`
	Brokers          []string  `json:"brokers"`
	SecurityProtocol string    `json:"security_protocol"`
	SASLMechanism    *string   `json:"sasl_mechanism,omitempty"`
	SASLUsername     *string   `json:"sasl_username,omitempty"`
	SASLPassword     *string   `json:"sasl_password,omitempty"`
	TLSCACert        string    `json:"-"`
	TLSClientCert    string    `json:"-"`
	TLSClientKey     string    `json:"-"`
}

// KafkaConnectionFrom converts a StreamConnection to the legacy KafkaConnection view.
func KafkaConnectionFrom(sc StreamConnection) KafkaConnection {
	return KafkaConnection{
		ID:               sc.ID,
		Brokers:          sc.Brokers,
		SecurityProtocol: sc.SecurityProtocol,
		SASLMechanism:    sc.SASLMechanism,
		SASLUsername:     sc.SASLUsername,
		SASLPassword:     sc.SASLPassword,
		TLSCACert:        sc.TLSCACert,
		TLSClientCert:    sc.TLSClientCert,
		TLSClientKey:     sc.TLSClientKey,
	}
}
