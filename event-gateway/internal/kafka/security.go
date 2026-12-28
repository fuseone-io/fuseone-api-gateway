// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"errors"
	"fmt"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"

	"github.com/fuseone/event-gateway/internal/brokertls"
	"github.com/fuseone/event-gateway/internal/model"
)

// SecurityOpts are the client options of a connection's security
// protocol, the same for every client (producer pool, stream consumers,
// admin). SSL and SASL_SSL verify the brokers; settings the protocol does
// not use are an error rather than ignored.
func SecurityOpts(conn model.KafkaConnection) ([]kgo.Opt, error) {
	var useTLS, useSASL bool
	switch conn.SecurityProtocol {
	case "", "PLAINTEXT":
	case "SSL":
		useTLS = true
	case "SASL_PLAINTEXT":
		useSASL = true
	case "SASL_SSL":
		useTLS, useSASL = true, true
	default:
		return nil, fmt.Errorf("unsupported security protocol %q (PLAINTEXT, SSL, SASL_PLAINTEXT or SASL_SSL)", conn.SecurityProtocol)
	}

	var opts []kgo.Opt
	material := brokertls.Material{CA: conn.TLSCACert, ClientCert: conn.TLSClientCert, ClientKey: conn.TLSClientKey}
	if useTLS {
		cfg, err := brokertls.Config(material)
		if err != nil {
			return nil, err
		}
		// franz-go sets each broker's host as the server name.
		opts = append(opts, kgo.DialTLSConfig(cfg))
	} else if material.Any() {
		return nil, errors.New("TLS settings need the SSL or SASL_SSL security protocol")
	}

	hasSASL := conn.SASLMechanism != nil && *conn.SASLMechanism != ""
	if !useSASL {
		if hasSASL {
			return nil, errors.New("SASL settings need the SASL_PLAINTEXT or SASL_SSL security protocol")
		}
		return opts, nil
	}
	if !hasSASL {
		return nil, errors.New("the SASL protocols need a SASL mechanism")
	}
	if conn.SASLUsername == nil || *conn.SASLUsername == "" || conn.SASLPassword == nil || *conn.SASLPassword == "" {
		return nil, errors.New("SASL needs a username and a password")
	}
	user, pass := *conn.SASLUsername, *conn.SASLPassword
	var mech sasl.Mechanism
	switch *conn.SASLMechanism {
	case "PLAIN":
		mech = plain.Auth{User: user, Pass: pass}.AsMechanism()
	case "SCRAM-SHA-256":
		mech = scram.Auth{User: user, Pass: pass}.AsSha256Mechanism()
	case "SCRAM-SHA-512":
		mech = scram.Auth{User: user, Pass: pass}.AsSha512Mechanism()
	default:
		return nil, fmt.Errorf("unsupported SASL mechanism %q (PLAIN, SCRAM-SHA-256 or SCRAM-SHA-512)", *conn.SASLMechanism)
	}
	return append(opts, kgo.SASL(mech)), nil
}
