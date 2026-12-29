// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"testing"
	"time"

	"github.com/fuseone/event-gateway/internal/model"
	"go.uber.org/zap"
)

// A Kafka tombstone and a present value of zero bytes are different records.
func TestKafkaEmptyValueAndTombstone(t *testing.T) {
	p, err := newKafkaProvider(model.StreamConnection{ConnectionType: "kafka", Brokers: kafkaCluster(t)}, KafkaSettings{}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	key := "same"
	for _, value := range [][]byte{nil, {}} {
		if _, err := p.Publish(ctx, "orders", PublishRequest{Key: &key, Value: value}); err != nil {
			t.Fatal(err)
		}
	}
	b, err := p.FetchOnce(ctx, "orders", "test-empty", "earliest", 2, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if len(b.Messages) != 2 {
		t.Fatalf("got %d records", len(b.Messages))
	}
	a, z := b.Messages[0], b.Messages[1]
	if a.Value != nil || z.Value == nil || len(z.Value) != 0 {
		t.Fatalf("broker values: %#v and %#v", a.Value, z.Value)
	}
	if v := a.Wire(); string(v.Value) != "null" || v.Encoding != "" {
		t.Errorf("tombstone: %+v", v)
	}
	if v := z.Wire(); string(v.Value) != `""` || v.Encoding != EncodingBase64 {
		t.Errorf("empty payload encoded as %s, encoding=%q", v.Value, v.Encoding)
	}
}
