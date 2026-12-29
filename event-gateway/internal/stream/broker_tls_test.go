// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bufio"
	"context"
	"crypto/tls"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kfake"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/testpki"
)

func ptr(s string) *string { return &s }

func kafkaCluster(t *testing.T, opts ...kfake.Opt) []string {
	t.Helper()
	c, err := kfake.NewCluster(append([]kfake.Opt{kfake.NumBrokers(1), kfake.SeedTopics(1, "orders")}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c.ListenAddrs()
}

// roundTrip publishes a message and reads it back through the provider:
// the producer, the client pool and a stream consumer all connect.
func roundTrip(t *testing.T, conn model.StreamConnection) error {
	t.Helper()
	conn.ID = uuid.New()
	conn.ConnectionType = "kafka"
	p, err := newKafkaProvider(conn, KafkaSettings{}, zap.NewNop())
	if err != nil {
		return err
	}
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if _, err := p.Publish(ctx, "orders", PublishRequest{Value: []byte(`{"n":1}`)}); err != nil {
		return err
	}
	batch, err := p.FetchOnce(ctx, "orders", "g-"+conn.ID.String(), "earliest", 1, 3*time.Second)
	if err != nil {
		return err
	}
	defer batch.Close()
	if msgs := batch.Messages; len(msgs) != 1 || string(msgs[0].Value) != `{"n":1}` {
		t.Fatalf("read back %d messages", len(msgs))
	}
	return nil
}

func TestKafkaTLS(t *testing.T) {
	good, wrong := testpki.New(t, "good"), testpki.New(t, "wrong")
	brokers := kafkaCluster(t, kfake.TLS(good.ServerTLS(t, false)))

	if err := roundTrip(t, model.StreamConnection{Brokers: brokers, SecurityProtocol: "SSL", TLSCACert: good.CAPEM}); err != nil {
		t.Fatalf("SSL with the right CA: %v", err)
	}
	for name, c := range map[string]model.StreamConnection{
		"wrong CA":         {Brokers: brokers, SecurityProtocol: "SSL", TLSCACert: wrong.CAPEM},
		"system roots":     {Brokers: brokers, SecurityProtocol: "SSL"},
		"PLAINTEXT on TLS": {Brokers: brokers, SecurityProtocol: "PLAINTEXT"},
	} {
		if err := roundTrip(t, c); err == nil {
			t.Errorf("%s: connected", name)
		}
	}
}

func TestKafkaMutualTLS(t *testing.T) {
	p := testpki.New(t, "mtls")
	brokers := kafkaCluster(t, kfake.TLS(p.ServerTLS(t, true)))
	with := model.StreamConnection{Brokers: brokers, SecurityProtocol: "SSL", TLSCACert: p.CAPEM,
		TLSClientCert: p.ClientCertPEM, TLSClientKey: p.ClientKeyPEM}
	if err := roundTrip(t, with); err != nil {
		t.Fatalf("with a client certificate: %v", err)
	}
	if err := roundTrip(t, model.StreamConnection{Brokers: brokers, SecurityProtocol: "SSL", TLSCACert: p.CAPEM}); err == nil {
		t.Fatal("connected without the client certificate")
	}
}

func TestKafkaSASLOverTLS(t *testing.T) {
	p := testpki.New(t, "sasl")
	brokers := kafkaCluster(t, kfake.TLS(p.ServerTLS(t, false)), kfake.EnableSASL(),
		kfake.Superuser("SCRAM-SHA-256", "svc", "s3cr3t-pw"))
	conn := func(pass string) model.StreamConnection {
		return model.StreamConnection{Brokers: brokers, SecurityProtocol: "SASL_SSL", TLSCACert: p.CAPEM,
			SASLMechanism: ptr("SCRAM-SHA-256"), SASLUsername: ptr("svc"), SASLPassword: ptr(pass)}
	}
	if err := roundTrip(t, conn("s3cr3t-pw")); err != nil {
		t.Fatalf("SASL_SSL: %v", err)
	}
	if err := roundTrip(t, conn("wrong")); err == nil {
		t.Fatal("connected with a wrong password")
	}
}

// natsServer is just enough of a NATS server to test the client's TLS: it
// asks for TLS in INFO, then answers PING with PONG.
func natsServer(t *testing.T, cfg *tls.Config) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write([]byte(`INFO {"server_id":"fake","version":"2.10.0","proto":1,"max_payload":1048576,"headers":true,"tls_required":true}` + "\r\n"))
				tc := tls.Server(c, cfg)
				if err := tc.Handshake(); err != nil {
					return
				}
				r := bufio.NewReader(tc)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if strings.HasPrefix(line, "PING") {
						if _, err := tc.Write([]byte("PONG\r\n")); err != nil {
							return
						}
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

func connectNATS(conn model.StreamConnection) error {
	conn.ConnectionType = "nats"
	p, err := newNATSProvider(conn, zap.NewNop())
	if err != nil {
		return err
	}
	return p.Close()
}

func TestNATSTLS(t *testing.T) {
	good, wrong := testpki.New(t, "good"), testpki.New(t, "wrong")
	addr := natsServer(t, good.ServerTLS(t, false))

	for name, c := range map[string]model.StreamConnection{
		"switch with the right CA":  {NATSURLs: []string{"nats://" + addr}, NATSTLS: true, TLSCACert: good.CAPEM},
		"tls:// with the right CA":  {NATSURLs: []string{"tls://" + addr}, TLSCACert: good.CAPEM},
		"switch and tls:// with CA": {NATSURLs: []string{"tls://" + addr}, NATSTLS: true, TLSCACert: good.CAPEM},
	} {
		if err := connectNATS(c); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]model.StreamConnection{
		"switch with a wrong CA":  {NATSURLs: []string{"nats://" + addr}, NATSTLS: true, TLSCACert: wrong.CAPEM},
		"tls:// with a wrong CA":  {NATSURLs: []string{"tls://" + addr}, TLSCACert: wrong.CAPEM},
		"switch with system CAs":  {NATSURLs: []string{"nats://" + addr}, NATSTLS: true},
		"CA without TLS selected": {NATSURLs: []string{"nats://" + addr}, TLSCACert: good.CAPEM},
	} {
		if err := connectNATS(c); err == nil {
			t.Errorf("%s: connected", name)
		}
	}
}

func TestNATSMutualTLS(t *testing.T) {
	p := testpki.New(t, "mtls")
	addr := natsServer(t, p.ServerTLS(t, true))
	base := model.StreamConnection{NATSURLs: []string{"nats://" + addr}, NATSTLS: true, TLSCACert: p.CAPEM}
	with := base
	with.TLSClientCert, with.TLSClientKey = p.ClientCertPEM, p.ClientKeyPEM
	if err := connectNATS(with); err != nil {
		t.Fatalf("with a client certificate: %v", err)
	}
	if err := connectNATS(base); err == nil {
		t.Fatal("connected without the client certificate")
	}
}
