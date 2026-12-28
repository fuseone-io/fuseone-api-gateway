// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"

	"github.com/fuseone/api-gateway/internal/model"
)

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// BrokerTLSConfig is a client configuration that verifies the server:
// against the CA bundle when given, the system roots otherwise, with an
// optional client certificate. The Event Gateway's brokertls.Config does
// the same. Errors never show the key.
func BrokerTLSConfig(caPEM, certPEM, keyPEM string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caPEM != "" {
		pool := x509.NewCertPool()
		rest, n := []byte(caPEM), 0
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
				return nil, errors.New("tls_ca_cert has an invalid certificate")
			}
			pool.AddCert(cert)
			n++
		}
		if n == 0 {
			return nil, errors.New("tls_ca_cert has no certificate")
		}
		cfg.RootCAs = pool
	}
	switch {
	case certPEM == "" && keyPEM == "":
	case certPEM == "" || keyPEM == "":
		return nil, errors.New("tls_client_cert and tls_client_key go together")
	default:
		cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
		if err != nil {
			return nil, errors.New("tls_client_cert and tls_client_key are not a valid pair")
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

func hasTLSMaterial(c *model.KafkaConnection) bool {
	return deref(c.TLSCACert) != "" || deref(c.TLSClientCert) != "" || deref(c.TLSClientKey) != ""
}

// KafkaSecurityOpts are the client options of a Kafka connection's security
// protocol, as the Event Gateway's kafka.SecurityOpts builds them: SSL and
// SASL_SSL verify the brokers, and settings the protocol does not use are
// an error.
func KafkaSecurityOpts(c *model.KafkaConnection) ([]kgo.Opt, error) {
	var useTLS, useSASL bool
	switch c.SecurityProtocol {
	case "", "PLAINTEXT":
	case "SSL":
		useTLS = true
	case "SASL_PLAINTEXT":
		useSASL = true
	case "SASL_SSL":
		useTLS, useSASL = true, true
	default:
		return nil, fmt.Errorf("unsupported security_protocol %q (PLAINTEXT, SSL, SASL_PLAINTEXT or SASL_SSL)", c.SecurityProtocol)
	}

	var opts []kgo.Opt
	if useTLS {
		cfg, err := BrokerTLSConfig(deref(c.TLSCACert), deref(c.TLSClientCert), deref(c.TLSClientKey))
		if err != nil {
			return nil, err
		}
		opts = append(opts, kgo.DialTLSConfig(cfg))
	} else if hasTLSMaterial(c) {
		return nil, errors.New("TLS settings need the SSL or SASL_SSL security_protocol")
	}

	mechName := deref(c.SASLMechanism)
	if !useSASL {
		if mechName != "" {
			return nil, errors.New("SASL settings need the SASL_PLAINTEXT or SASL_SSL security_protocol")
		}
		return opts, nil
	}
	user, pass := deref(c.SASLUsername), deref(c.SASLPassword)
	if mechName == "" || user == "" || pass == "" {
		return nil, errors.New("the SASL protocols need sasl_mechanism, sasl_username and sasl_password")
	}
	var mech sasl.Mechanism
	switch mechName {
	case "PLAIN":
		mech = plain.Auth{User: user, Pass: pass}.AsMechanism()
	case "SCRAM-SHA-256":
		mech = scram.Auth{User: user, Pass: pass}.AsSha256Mechanism()
	case "SCRAM-SHA-512":
		mech = scram.Auth{User: user, Pass: pass}.AsSha512Mechanism()
	default:
		return nil, fmt.Errorf("unsupported sasl_mechanism %q (PLAIN, SCRAM-SHA-256 or SCRAM-SHA-512)", mechName)
	}
	return append(opts, kgo.SASL(mech)), nil
}

// ValidateNATSTLS checks a NATS connection's TLS settings the way the Event
// Gateway uses them: with the TLS switch or a tls:// URL only.
func ValidateNATSTLS(c *model.KafkaConnection) error {
	useTLS := c.NATSTLS
	for _, u := range c.NATSURLs {
		if len(u) >= 6 && strings.EqualFold(u[:6], "tls://") {
			useTLS = true
		}
	}
	if !useTLS {
		if hasTLSMaterial(c) {
			return errors.New("TLS settings need nats_tls or tls:// URLs")
		}
		return nil
	}
	_, err := BrokerTLSConfig(deref(c.TLSCACert), deref(c.TLSClientCert), deref(c.TLSClientKey))
	return err
}
