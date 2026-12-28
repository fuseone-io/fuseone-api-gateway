// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/testpki"
)

func sp(s string) *string { return &s }

// The same rules as the Event Gateway's kafka.SecurityOpts.
func TestKafkaSecurityOptsRules(t *testing.T) {
	p := testpki.New(t, "a")
	sasl := func(proto, mech string) model.KafkaConnection {
		return model.KafkaConnection{SecurityProtocol: proto, SASLMechanism: sp(mech), SASLUsername: sp("u"), SASLPassword: sp("s3cr3t-pw")}
	}
	withTLS := func(c model.KafkaConnection, ca, cert, key string) model.KafkaConnection {
		c.TLSCACert, c.TLSClientCert, c.TLSClientKey = sp(ca), sp(cert), sp(key)
		return c
	}
	for name, c := range map[string]model.KafkaConnection{
		"PLAINTEXT":        {SecurityProtocol: "PLAINTEXT"},
		"SSL":              {SecurityProtocol: "SSL"},
		"SSL with mTLS":    withTLS(model.KafkaConnection{SecurityProtocol: "SSL"}, p.CAPEM, p.ClientCertPEM, p.ClientKeyPEM),
		"SASL_PLAINTEXT":   sasl("SASL_PLAINTEXT", "SCRAM-SHA-256"),
		"SASL_SSL":         sasl("SASL_SSL", "PLAIN"),
		"empty TLS fields": withTLS(model.KafkaConnection{SecurityProtocol: "PLAINTEXT"}, "", "", ""),
	} {
		if _, err := KafkaSecurityOpts(&c); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]model.KafkaConnection{
		"unknown protocol":      {SecurityProtocol: "TLS"},
		"unknown mechanism":     sasl("SASL_SSL", "GSSAPI"),
		"SASL without password": {SecurityProtocol: "SASL_SSL", SASLMechanism: sp("PLAIN"), SASLUsername: sp("u")},
		"SASL on SSL":           sasl("SSL", "PLAIN"),
		"CA on PLAINTEXT":       withTLS(model.KafkaConnection{SecurityProtocol: "PLAINTEXT"}, p.CAPEM, "", ""),
		"bad CA":                withTLS(model.KafkaConnection{SecurityProtocol: "SSL"}, "x", "", ""),
		"cert without key":      withTLS(model.KafkaConnection{SecurityProtocol: "SSL"}, "", p.ClientCertPEM, ""),
	} {
		_, err := KafkaSecurityOpts(&c)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "s3cr3t-pw") || strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Errorf("%s: error shows a secret: %v", name, err)
		}
	}
}

// The topic browser connects with the connection's TLS settings.
func TestKafkaDirectClientTLS(t *testing.T) {
	good, wrong := testpki.New(t, "good"), testpki.New(t, "wrong")
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, "orders"), kfake.TLS(good.ServerTLS(t, false)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	list := func(ca string) ([]string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn := &model.KafkaConnection{Brokers: c.ListenAddrs(), SecurityProtocol: "SSL", TLSCACert: sp(ca)}
		return NewKafkaDirectClient(conn, zap.NewNop()).ListTopics(ctx)
	}
	topics, err := list(good.CAPEM)
	if err != nil || len(topics) != 1 || topics[0] != "orders" {
		t.Fatalf("right CA: %v %v", topics, err)
	}
	if _, err := list(wrong.CAPEM); err == nil {
		t.Fatal("wrong CA: listed topics")
	}
}
