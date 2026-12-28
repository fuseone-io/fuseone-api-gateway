// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package brokertls builds the TLS client configuration of a broker
// connection, Kafka or NATS.
package brokertls

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
)

// Material is a connection's TLS settings, in PEM. All are optional.
type Material struct {
	// CA verifies the servers instead of the system's roots.
	CA string
	// ClientCert and ClientKey authenticate the client (mutual TLS).
	ClientCert, ClientKey string
}

// Any says whether any setting is given.
func (m Material) Any() bool { return m.CA != "" || m.ClientCert != "" || m.ClientKey != "" }

// Config is a client configuration that verifies the server: against CA
// when given, the system roots otherwise. Errors never show the key.
func Config(m Material) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if m.CA != "" {
		pool, err := CertPool(m.CA)
		if err != nil {
			return nil, err
		}
		cfg.RootCAs = pool
	}
	switch {
	case m.ClientCert == "" && m.ClientKey == "":
	case m.ClientCert == "" || m.ClientKey == "":
		return nil, errors.New("tls: the client certificate and its key go together")
	default:
		cert, err := tls.X509KeyPair([]byte(m.ClientCert), []byte(m.ClientKey))
		if err != nil {
			return nil, errors.New("tls: the client certificate and key are not a valid pair")
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// CertPool holds the certificates of a PEM bundle, at least one.
func CertPool(bundle string) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	rest, n := []byte(bundle), 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("tls: the CA bundle has an invalid certificate")
		}
		pool.AddCert(cert)
		n++
	}
	if n == 0 {
		return nil, errors.New("tls: the CA bundle has no certificate")
	}
	return pool, nil
}
