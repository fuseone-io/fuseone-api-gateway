// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kfake"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
)

// A Kafka provider uses one client for publishing, the admin calls and
// pings, whether they succeed or fail, and Close closes it: nothing
// creates another behind its back.
func TestKafkaProviderOwnsOneClient(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for i := 0; i < 3; i++ {
		if _, err := p.Publish(ctx, "orders", PublishRequest{Value: json.RawMessage(`{"n":1}`)}); err != nil {
			t.Fatalf("publish: %v", err)
		}
		done, stop := context.WithCancel(ctx)
		stop()
		if _, err := p.Publish(done, "orders", PublishRequest{Value: json.RawMessage(`{}`)}); err == nil {
			t.Fatal("publish on a cancelled context succeeded")
		}
		if _, err := p.ListGroups(ctx, "orders", "fo"); err != nil {
			t.Fatalf("list groups: %v", err)
		}
		_, _ = p.DescribeGroup(ctx, "orders", "fo-missing")
		_ = p.ResetGroup(ctx, "orders", "fo-missing", "earliest")
		if err := p.Ping(ctx); err != nil {
			t.Fatalf("ping: %v", err)
		}
	}

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	// A closed client fails its requests; a recreated one would answer.
	short, cancelShort := context.WithTimeout(ctx, time.Second)
	defer cancelShort()
	if err := p.Ping(short); err == nil {
		t.Fatal("ping after Close answered: a client is still open")
	}
}
