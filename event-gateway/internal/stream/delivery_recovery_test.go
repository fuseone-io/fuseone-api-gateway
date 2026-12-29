// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kadm"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
)

// Use kfake by default. TEST_KAFKA_ADDR selects a disposable local broker.
func latestDelivery(t *testing.T) deliveryCase {
	t.Helper()
	addr := os.Getenv("TEST_KAFKA_ADDR")
	if addr == "" {
		return kafkaDelivery(t)
	}
	p, err := newKafkaProvider(model.StreamConnection{ID: uuid.New(), ConnectionType: "kafka", Brokers: []string{addr}}, KafkaSettings{}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	topic := "review-" + uuid.NewString()
	admin := kadm.NewClient(p.client)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := admin.CreateTopic(ctx, 1, 1, nil, topic); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.DeleteTopic(ctx, topic); err != nil {
			t.Log(err)
		}
	})
	produceFive(t, p, topic)
	return deliveryCase{provider: p, topic: topic, ordered: true}
}

// Closing before the first Ack must not move the group past that record.
func TestKafkaLatestFirstDelivery(t *testing.T) {
	c := latestDelivery(t)
	p, topic := c.provider, c.topic
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	publish := func(v int) {
		t.Helper()
		if _, err := p.Publish(ctx, topic, PublishRequest{Value: []byte(fmt.Sprint(v))}); err != nil {
			t.Fatal(err)
		}
	}

	group := "orders-sse-" + uuid.NewString()
	receive := func() Message {
		t.Helper()
		ch, closer, err := p.Subscribe(ctx, topic, group, "latest")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { closer.Close(); waitClosed(t, ch, "reconnect") }()
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for i := 1; ; i++ {
			select {
			case m, ok := <-ch:
				if !ok {
					t.Fatal("stream ended")
				}
				return m
			case <-ticker.C:
				publish(i)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	first := receive() // close without acknowledging
	second := receive()
	t.Logf("stream first offset=%d, next offset=%d", first.Offset, second.Offset)
	if first.Offset != second.Offset {
		t.Errorf("unacknowledged first record skipped")
	}
}

// A successful empty poll must preserve its starting position between calls.
func TestKafkaLatestEmptyPoll(t *testing.T) {
	c := latestDelivery(t)
	p, topic := c.provider, c.topic
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	restGroup := "orders-rest-" + uuid.NewString()
	batch, err := p.FetchOnce(ctx, topic, restGroup, "latest", 100, 2200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer batch.Close()
	if len(batch.Messages) != 0 {
		t.Fatal("expected timeout")
	}
	if err := batch.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	batch.Close()
	if _, err := p.Publish(ctx, topic, PublishRequest{Value: []byte("42")}); err != nil {
		t.Fatal(err)
	}
	batch, err = p.FetchOnce(ctx, topic, restGroup, "latest", 1, 2200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer batch.Close()
	if len(batch.Messages) == 0 || string(batch.Messages[0].Value) != "42" {
		t.Errorf("REST with latest: after empty poll and publish, got %s, want 42", values(batch.Messages))
	}
}

func TestJetStreamBatchHonorsCommitDeadline(t *testing.T) {
	c := jetStreamDelivery(t)
	batch, err := c.provider.FetchOnce(context.Background(), c.topic, "rest-"+uuid.NewString(), "earliest", 2, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer batch.Close()
	if len(batch.Messages) != 2 {
		t.Fatal("expected two messages")
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := batch.Commit(ctx); err == nil {
		t.Fatal("commit succeeded with an expired deadline")
	}
}
