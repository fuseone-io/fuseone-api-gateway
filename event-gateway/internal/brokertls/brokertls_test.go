// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package brokertls

import (
	"crypto/tls"
	"strings"
	"testing"

	"github.com/fuseone/event-gateway/internal/testpki"
)

func TestConfig(t *testing.T) {
	p, other := testpki.New(t, "a"), testpki.New(t, "b")

	cfg, err := Config(Material{})
	if err != nil || cfg.RootCAs != nil || len(cfg.Certificates) != 0 {
		t.Fatalf("no material: system roots expected, got %+v %v", cfg, err)
	}
	if cfg.MinVersion < tls.VersionTLS12 || cfg.InsecureSkipVerify {
		t.Fatalf("weak config: %+v", cfg)
	}

	cfg, err = Config(Material{CA: p.CAPEM, ClientCert: p.ClientCertPEM, ClientKey: p.ClientKeyPEM})
	if err != nil || cfg.RootCAs == nil || len(cfg.Certificates) != 1 {
		t.Fatalf("full material: %+v %v", cfg, err)
	}

	for name, m := range map[string]Material{
		"CA without a certificate": {CA: "not a pem"},
		"CA with a key only":       {CA: p.ClientKeyPEM},
		"certificate without key":  {ClientCert: p.ClientCertPEM},
		"key without certificate":  {ClientKey: p.ClientKeyPEM},
		"mismatched pair":          {ClientCert: p.ClientCertPEM, ClientKey: other.ClientKeyPEM},
	} {
		if _, err := Config(m); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Errorf("%s: error shows the key: %v", name, err)
		}
	}
}
