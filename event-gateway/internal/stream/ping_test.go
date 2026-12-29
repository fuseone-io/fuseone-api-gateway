// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kfake"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
)

func TestKafkaPing(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1))
	if err != nil {
		t.Fatal(err)
	}
	p, err := newKafkaProvider(model.StreamConnection{
		ID: uuid.New(), ConnectionType: "kafka", Brokers: cluster.ListenAddrs(),
	}, KafkaSettings{}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Ping(ctx); err != nil {
		t.Fatalf("broker up: %v", err)
	}

	cluster.Close()
	ctx, cancel = context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := p.Ping(ctx); err == nil {
		t.Fatal("broker down: no error")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("broker down: took %s past the deadline", took)
	}
}

// natsPingServer speaks just enough NATS for a connection and its pings, until
// stop is closed.
func natsPingServer(t *testing.T) (url string, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns <- c
			go func(c net.Conn) {
				_, _ = c.Write([]byte(`INFO {"server_id":"test","version":"2.10.0","max_payload":1048576}` + "\r\n"))
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if strings.HasPrefix(line, "PING") {
						_, _ = c.Write([]byte("PONG\r\n"))
					}
				}
			}(c)
		}
	}()
	return "nats://" + ln.Addr().String(), func() {
		ln.Close()
		for {
			select {
			case c := <-conns:
				c.Close()
			default:
				return
			}
		}
	}
}

func TestNATSPing(t *testing.T) {
	url, stop := natsPingServer(t)
	p, err := newNATSProvider(model.StreamConnection{
		ID: uuid.New(), ConnectionType: "nats", NATSURLs: []string{url},
	}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Ping(ctx); err != nil {
		t.Fatalf("server up: %v", err)
	}

	stop()
	ctx, cancel = context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := p.Ping(ctx); err == nil {
		t.Fatal("server down: no error")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("server down: took %s past the deadline", took)
	}
}
