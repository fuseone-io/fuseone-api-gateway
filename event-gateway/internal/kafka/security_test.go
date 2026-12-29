// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"strings"
	"testing"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/testpki"
)

func str(s string) *string { return &s }

func TestSecurityOptsRules(t *testing.T) {
	p := testpki.New(t, "a")
	sasl := func(proto, mech string) model.KafkaConnection {
		return model.KafkaConnection{SecurityProtocol: proto, SASLMechanism: str(mech), SASLUsername: str("u"), SASLPassword: str("s3cr3t-pw")}
	}
	ok := map[string]model.KafkaConnection{
		"empty is PLAINTEXT": {},
		"PLAINTEXT":          {SecurityProtocol: "PLAINTEXT"},
		"SSL":                {SecurityProtocol: "SSL"},
		"SSL with CA":        {SecurityProtocol: "SSL", TLSCACert: p.CAPEM},
		"SSL with mTLS":      {SecurityProtocol: "SSL", TLSCACert: p.CAPEM, TLSClientCert: p.ClientCertPEM, TLSClientKey: p.ClientKeyPEM},
		"SASL_PLAINTEXT":     sasl("SASL_PLAINTEXT", "SCRAM-SHA-256"),
		"SASL_SSL PLAIN":     sasl("SASL_SSL", "PLAIN"),
		"SASL_SSL SCRAM-512": sasl("SASL_SSL", "SCRAM-SHA-512"),
	}
	for name, c := range ok {
		if _, err := SecurityOpts(c); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := map[string]model.KafkaConnection{
		"unknown protocol":        {SecurityProtocol: "TLS"},
		"lowercase is not a name": {SecurityProtocol: "ssl"},
		"unknown mechanism":       sasl("SASL_SSL", "GSSAPI"),
		"SASL without mechanism":  {SecurityProtocol: "SASL_SSL", SASLUsername: str("u"), SASLPassword: str("s3cr3t-pw")},
		"SASL without password":   {SecurityProtocol: "SASL_PLAINTEXT", SASLMechanism: str("PLAIN"), SASLUsername: str("u")},
		"SASL without username":   {SecurityProtocol: "SASL_PLAINTEXT", SASLMechanism: str("PLAIN"), SASLPassword: str("s3cr3t-pw")},
		"SASL on PLAINTEXT":       sasl("PLAINTEXT", "PLAIN"),
		"SASL on SSL":             sasl("SSL", "PLAIN"),
		"CA on PLAINTEXT":         {SecurityProtocol: "PLAINTEXT", TLSCACert: p.CAPEM},
		"client cert on SASL_PLAINTEXT": func() model.KafkaConnection {
			c := sasl("SASL_PLAINTEXT", "PLAIN")
			c.TLSClientCert, c.TLSClientKey = p.ClientCertPEM, p.ClientKeyPEM
			return c
		}(),
		"bad CA": {SecurityProtocol: "SSL", TLSCACert: "x"},
	}
	for name, c := range bad {
		_, err := SecurityOpts(c)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), "s3cr3t-pw") || strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Errorf("%s: error shows the password: %v", name, err)
		}
	}
}

// Every client is built with the same options: the stream consumer refuses
// what the shared client refuses.
func TestClientsRefuseTheSameSettings(t *testing.T) {
	c := model.KafkaConnection{Brokers: []string{"127.0.0.1:1"}, SecurityProtocol: "SASL_SSL", SASLMechanism: str("GSSAPI"), SASLUsername: str("u"), SASLPassword: str("s3cr3t-pw")}
	if _, err := NewClient(c); err == nil {
		t.Error("client accepted an unknown mechanism")
	}
	if _, err := NewStreamConsumer(c, Settings{}, CommitMarks, "t", "g", "latest", nopLogger()); err == nil {
		t.Error("stream consumer accepted an unknown mechanism")
	}
}
