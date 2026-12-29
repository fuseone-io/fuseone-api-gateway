// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
)

type fixedRecordTime struct{ ts time.Time }

func (h fixedRecordTime) OnProduceRecordBuffered(r *kgo.Record) { r.Timestamp = h.ts }

func TestProducePreservesMilliseconds(t *testing.T) {
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, "orders"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	want := time.Date(2026, 12, 28, 15, 4, 5, 123000000, time.UTC)
	client, err := kgo.NewClient(kgo.SeedBrokers(c.ListenAddrs()...), kgo.WithHooks(fixedRecordTime{want}))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := Produce(ctx, client, "orders", ProduceRequest{Value: []byte("1")})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Timestamp.Equal(want) {
		t.Errorf("timestamp %s, want %s", got.Timestamp.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}
