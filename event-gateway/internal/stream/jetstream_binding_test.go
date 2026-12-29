// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/fuseone/event-gateway/internal/model"
)

// Only a consumer filtered to this Event API's subject can back a read.
// A bind by name alone also accepts an unfiltered or multi-filter consumer.
func TestJetStreamReadRequiresExactFilter(t *testing.T) {
	for _, mode := range []string{"unfiltered", "multiple", "other"} {
		t.Run(mode, func(t *testing.T) {
			p, prefix := jetStream(t, nil)
			name := "OPS_" + prefix
			a, b := prefix+".a", prefix+".b"
			_, err := p.js.AddStream(&nats.StreamConfig{Name: name, Subjects: []string{prefix + ".>"}, Storage: nats.MemoryStorage})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.js.DeleteStream(name) })
			cfg := &nats.ConsumerConfig{Durable: "eg-rest-test", AckPolicy: nats.AckExplicitPolicy}
			switch mode {
			case "multiple":
				cfg.FilterSubjects = []string{a, b}
			case "other":
				cfg.FilterSubject = b
			}
			if _, err := p.js.AddConsumer(name, cfg); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, err := p.Publish(ctx, b, PublishRequest{Value: []byte(`"b"`)}); err != nil {
				t.Fatal(err)
			}
			batch, err := p.FetchOnce(ctx, a, cfg.Durable, "earliest", 1, time.Second)
			if batch != nil {
				defer batch.Close()
				for _, m := range batch.Messages {
					t.Errorf("subject a received %s from b", m.Value)
				}
			}
			if !errors.Is(err, ErrGroupOfOtherSubject) {
				t.Errorf("fetch: got %v, want ErrGroupOfOtherSubject", err)
			}
			_, closer, err := p.Subscribe(ctx, a, cfg.Durable, "earliest")
			if closer != nil {
				closer.Close()
			}
			if !errors.Is(err, ErrGroupOfOtherSubject) {
				t.Errorf("subscribe: got %v, want ErrGroupOfOtherSubject", err)
			}
			info, err := p.js.ConsumerInfo(name, cfg.Durable)
			if err != nil || info.Delivered.Consumer != 0 {
				t.Fatalf("unrelated group advanced or removed: %v %v", info, err)
			}
		})
	}
}

// Converting this many seconds to nanoseconds would wrap to 290ms.
func TestJetStreamRejectsUnrepresentableAge(t *testing.T) {
	p, topic := jetStream(t, &model.NATSStreamSettings{MaxAgeSeconds: 18446744074})
	dropStreams(t, p, topic)
	if _, err := p.Publish(context.Background(), topic, PublishRequest{Value: []byte("1")}); err == nil {
		info, err := p.js.StreamInfo(subjectToStream(topic))
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("stream created with a wrapped lifetime of %v", info.Config.MaxAge)
	}
}

// The stream that used to hold a subject may stay online after the
// operator moves that subject. A cached name must not pin reads to it.
func TestJetStreamFollowsMovedSubject(t *testing.T) {
	p, prefix := jetStream(t, nil)
	ctx := context.Background()
	topic := prefix + ".a"
	old, newName := "OLD_"+prefix, "NEW_"+prefix
	cfg := &nats.StreamConfig{Name: old, Subjects: []string{topic, prefix + ".b"}, Storage: nats.MemoryStorage}
	if _, err := p.js.AddStream(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.js.DeleteStream(old); _ = p.js.DeleteStream(newName) })
	if _, err := p.Publish(ctx, topic, PublishRequest{Value: []byte("1")}); err != nil {
		t.Fatal(err)
	}
	cfg.Subjects = []string{prefix + ".b"}
	if _, err := p.js.UpdateStream(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := p.js.AddStream(&nats.StreamConfig{Name: newName, Subjects: []string{topic}, Storage: nats.MemoryStorage}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.js.AddConsumer(newName, &nats.ConsumerConfig{Durable: "eg-new", AckPolicy: nats.AckExplicitPolicy, FilterSubject: topic}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Publish(ctx, topic, PublishRequest{Value: []byte("2")}); err != nil {
		t.Fatal(err)
	}
	if gs, err := p.ListGroups(ctx, topic, "eg-"); err != nil || len(gs) != 1 || gs[0].GroupID != "eg-new" {
		t.Errorf("list after move: %v %v", gs, err)
	}
	if _, err := p.DescribeGroup(ctx, topic, "eg-new"); err != nil {
		t.Errorf("describe after move: %v", err)
	}
	batch, err := p.FetchOnce(ctx, topic, "eg-read", "earliest", 1, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer batch.Close()
	if len(batch.Messages) != 1 || string(batch.Messages[0].Value) != "2" {
		t.Errorf("read after move: %+v", batch.Messages)
	}
}

// A session must not adopt a durable group and delete it on close.
func TestJetStreamSessionRejectsExistingGroup(t *testing.T) {
	p, s := jetStream(t, nil)
	dropStreams(t, p, s)
	ctx := context.Background()
	if err := p.ResetGroup(ctx, s, "eg-ws-test", "earliest"); err != nil {
		t.Fatal(err)
	}
	ch, closer, err := p.SubscribeSession(ctx, s, "eg-ws-test", "earliest")
	if err == nil {
		closer.Close()
		waitClosed(t, ch, "session on existing consumer")
		t.Error("a session adopted a named group")
	}
	if _, err := p.DescribeGroup(ctx, s, "eg-ws-test"); err != nil {
		t.Errorf("lost existing group: %v", err)
	}
}

// The default stream name can collide or contain a path separator even
// when the subject is valid. Keep the first stream and find both again.
func TestJetStreamCreatesDistinctStreams(t *testing.T) {
	p, s := jetStream(t, nil)
	topics := []string{s + ".a", s + "_a", s + "/path"}
	dropStreams(t, p, topics...)
	ctx := context.Background()
	seen := map[string]bool{}
	for i, topic := range topics {
		if _, err := p.Publish(ctx, topic, PublishRequest{Value: []byte("1")}); err != nil {
			t.Errorf("publish %q: %v", topic, err)
			continue
		}
		name, err := p.js.StreamNameBySubject(topic)
		if err != nil || seen[name] || (i == 0 && name != subjectToStream(topic)) {
			t.Errorf("stream %q for %q: %v", name, topic, err)
		}
		seen[name] = true
		b, err := p.FetchOnce(ctx, topic, "g", "earliest", 1, time.Second)
		if err != nil {
			t.Error(err)
			continue
		}
		if len(b.Messages) != 1 {
			t.Errorf("unexpected batch for %s: %v", topic, b.Messages)
		}
		b.Close()
	}
}
