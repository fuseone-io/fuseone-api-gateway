// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/kafka"
	"github.com/fuseone/event-gateway/internal/model"
)

// waitClosed fails unless ch is closed within a few seconds, discarding
// messages.
func waitClosed(t *testing.T, ch <-chan Message, what string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatalf("%s: the session outlived its provider", what)
		}
	}
}

// Closing a provider, as a connection edit does, ends the sessions opened
// on it, so clients reconnect with the new settings; calls made after it
// fail at once.
func TestKafkaProviderCloseEndsItsSessions(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, "orders"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	p, err := newKafkaProvider(model.StreamConnection{
		ID: uuid.New(), ConnectionType: "kafka", Brokers: cluster.ListenAddrs(),
	}, KafkaSettings{}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}

	ch, closer, err := p.Subscribe(context.Background(), "orders", "fo-sse", "latest")
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	fetched := make(chan error, 1)
	go func() {
		_, err := p.FetchOnce(context.Background(), "orders", "fo-rest", "latest", 10, time.Minute)
		fetched <- err
	}()
	time.Sleep(200 * time.Millisecond)

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, ch, "subscribe")
	select {
	case <-fetched:
	case <-time.After(5 * time.Second):
		t.Fatal("fetch: the request outlived its provider")
	}

	start := time.Now()
	if _, err := p.Publish(context.Background(), "orders", PublishRequest{Value: []byte(`{}`)}); !errors.Is(err, ErrClosed) {
		t.Fatalf("publish after Close: %v, want ErrClosed", err)
	}
	if _, _, err := p.Subscribe(context.Background(), "orders", "fo", "latest"); !errors.Is(err, ErrClosed) {
		t.Fatalf("subscribe after Close: %v, want ErrClosed", err)
	}
	if _, err := p.FetchOnce(context.Background(), "orders", "fo", "latest", 1, time.Minute); !errors.Is(err, ErrClosed) {
		t.Fatalf("fetch after Close: %v, want ErrClosed", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("calls after Close took %s", took)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestNATSProviderCloseEndsItsSessions(t *testing.T) {
	url, stop := natsPingServer(t)
	defer stop()
	p, err := newNATSProvider(model.StreamConnection{
		ID: uuid.New(), ConnectionType: "nats", NATSURLs: []string{url},
	}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	ch, closer, err := p.Subscribe(context.Background(), "orders", "fo-sse", "latest")
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, ch, "subscribe")
	if _, err := p.Publish(context.Background(), "orders", PublishRequest{Value: []byte(`{}`)}); !errors.Is(err, ErrClosed) {
		t.Fatalf("publish after Close: %v, want ErrClosed", err)
	}
	if _, _, err := p.Subscribe(context.Background(), "orders", "fo", "latest"); !errors.Is(err, ErrClosed) {
		t.Fatalf("subscribe after Close: %v, want ErrClosed", err)
	}
}

// The kafka.* settings reach the clients.
func TestKafkaSettingsReachTheClients(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, "orders"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	settings := KafkaSettings{
		MaxPollRecords:  7,
		SessionTimeout:  45 * time.Second,
		Heartbeat:       4 * time.Second,
		MaxMessageBytes: 2 << 20,
	}
	p, err := newKafkaProvider(model.StreamConnection{
		ID: uuid.New(), ConnectionType: "kafka", Brokers: cluster.ListenAddrs(),
	}, settings, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })

	if got := p.client.OptValue(kgo.ProducerBatchMaxBytes); got != int32(2<<20) {
		t.Errorf("producer batch max bytes = %v", got)
	}
	consumer, err := p.newConsumer(kafka.CommitMarks, "orders", "fo", "latest")
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Client().Close()
	if got := consumer.Client().OptValue(kgo.SessionTimeout); got != 45*time.Second {
		t.Errorf("session timeout = %v", got)
	}
	if got := consumer.Client().OptValue(kgo.HeartbeatInterval); got != 4*time.Second {
		t.Errorf("heartbeat = %v", got)
	}
	if got := consumer.MaxPollRecords(); got != 7 {
		t.Errorf("max poll records = %d", got)
	}
}
