// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/stream"
)

// fakeSource serves a list of Event APIs, as ListActive does.
type fakeSource struct {
	mu   sync.Mutex
	apis []repository.EventApiWithConnection
}

func (f *fakeSource) set(apis ...repository.EventApiWithConnection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.apis = apis
}

func (f *fakeSource) ListActive(context.Context) ([]repository.EventApiWithConnection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]repository.EventApiWithConnection(nil), f.apis...), nil
}

func eventAPI(slug string, conn model.StreamConnection) repository.EventApiWithConnection {
	var api repository.EventApiWithConnection
	api.ID = uuid.New()
	api.Slug = slug
	api.Status = "active"
	api.KafkaConnectionID = conn.ID
	api.Connection = conn
	return api
}

// freeAddr is a local address nothing listens on, for now.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// natsServerAt speaks just enough NATS on addr for a client to connect,
// until the test ends.
func natsServerAt(t *testing.T, addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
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
}

func TestEditingAConnectionReplacesItsProvider(t *testing.T) {
	src := &fakeSource{}
	conn := model.StreamConnection{ID: uuid.New(), ConnectionType: "kafka", Brokers: []string{"127.0.0.1:1"}}
	api := eventAPI("orders", conn)
	src.set(api)
	pool := stream.NewProviderPool(stream.Settings{}, zap.NewNop())
	defer pool.Close()
	cm := NewConfigManager(src, pool, zap.NewNop())
	ctx := context.Background()

	if err := cm.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	before, ok := cm.GetBySlug("orders")
	if !ok {
		t.Fatal("not routed")
	}
	if err := cm.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	if same, _ := cm.GetBySlug("orders"); same.Provider != before.Provider {
		t.Fatal("a reload without changes replaced the provider")
	}

	edited := api
	edited.Connection.Brokers = []string{"127.0.0.1:2"}
	src.set(edited)
	if err := cm.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	after, ok := cm.GetBySlug("orders")
	if !ok || after.Provider == before.Provider {
		t.Fatal("the edited connection kept its provider")
	}
	if _, err := before.Provider.Publish(ctx, "orders", stream.PublishRequest{}); !errors.Is(err, stream.ErrClosed) {
		t.Fatalf("the replaced provider is still open: %v", err)
	}

	src.set()
	if err := cm.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := after.Provider.Publish(ctx, "orders", stream.PublishRequest{}); !errors.Is(err, stream.ErrClosed) {
		t.Fatalf("a provider no Event API uses is still open: %v", err)
	}
}

// An Event API whose broker is down at startup is retried with backoff,
// and routed once the broker is up.
func TestUnavailableEventAPIsAreRetried(t *testing.T) {
	addr := freeAddr(t)
	src := &fakeSource{}
	conn := model.StreamConnection{ID: uuid.New(), ConnectionType: "nats", NATSURLs: []string{"nats://" + addr}}
	src.set(eventAPI("orders", conn))
	pool := stream.NewProviderPool(stream.Settings{}, zap.NewNop())
	defer pool.Close()
	cm := NewConfigManager(src, pool, zap.NewNop())
	cm.retryMin, cm.retryMax = 10*time.Millisecond, 40*time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var refreshes atomic.Int32
	go cm.RetryUnavailable(ctx, func(ctx context.Context) {
		refreshes.Add(1)
		_ = cm.LoadAll(ctx)
	})

	if err := cm.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := cm.GetBySlug("orders"); ok || cm.Unavailable() != 1 {
		t.Fatal("an Event API without a provider was routed")
	}
	time.Sleep(200 * time.Millisecond)
	if refreshes.Load() < 2 {
		t.Fatalf("%d retries in 200ms", refreshes.Load())
	}

	natsServerAt(t, addr)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := cm.GetBySlug("orders"); ok && cm.Unavailable() == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the Event API was not routed once its broker was up")
		}
		time.Sleep(10 * time.Millisecond)
	}
	settled := refreshes.Load()
	time.Sleep(200 * time.Millisecond)
	if n := refreshes.Load(); n != settled {
		t.Fatalf("%d retries after every Event API was available", n-settled)
	}
}
