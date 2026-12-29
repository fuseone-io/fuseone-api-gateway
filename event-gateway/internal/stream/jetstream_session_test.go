// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

// A named group keeps its position after the session: its consumer stays,
// with no idle limit.
func TestJetStreamNamedGroupOutlivesItsSession(t *testing.T) {
	c := jetStreamDelivery(t)
	p := c.provider.(*natsProvider)
	group := "orders-sse-" + uuid.NewString()
	ch, closer, err := p.Subscribe(context.Background(), c.topic, group, "earliest")
	if err != nil {
		t.Fatal(err)
	}
	next(t, ch).Ack()
	closer.Close()
	waitClosed(t, ch, "named group")

	info, err := p.js.ConsumerInfo(subjectToStream(c.topic), sanitizeName(group))
	if err != nil {
		t.Fatalf("the group's consumer is gone: %v", err)
	}
	if info.Config.InactiveThreshold != 0 {
		t.Fatalf("named group expires after %v idle", info.Config.InactiveThreshold)
	}
}

// A session without a group has a consumer that expires once idle, and
// that the session removes when it ends.
func TestJetStreamSessionRemovesItsConsumer(t *testing.T) {
	c := jetStreamDelivery(t)
	p := c.provider.(*natsProvider)
	group := "orders-sse-" + uuid.NewString()[:8]
	ch, closer, err := p.SubscribeSession(context.Background(), c.topic, group, "earliest")
	if err != nil {
		t.Fatal(err)
	}
	next(t, ch).Ack()
	info, err := p.js.ConsumerInfo(subjectToStream(c.topic), sanitizeName(group))
	if err != nil {
		t.Fatal(err)
	}
	if info.Config.InactiveThreshold != sessionConsumerIdle {
		t.Fatalf("session consumer idle limit %v, want %v", info.Config.InactiveThreshold, sessionConsumerIdle)
	}
	closer.Close()
	waitClosed(t, ch, "session")
	if _, err := p.js.ConsumerInfo(subjectToStream(c.topic), sanitizeName(group)); !errors.Is(err, nats.ErrConsumerNotFound) {
		t.Fatalf("session consumer left behind: %v", err)
	}
}

// A session whose consumer was removed (the group deleted or reset, or the
// consumer expired) ends instead of fetching from nothing.
func TestJetStreamSessionEndsWithItsConsumer(t *testing.T) {
	c := jetStreamDelivery(t)
	p := c.provider.(*natsProvider)
	for name, subscribe := range map[string]func(context.Context, string, string, string) (<-chan Message, interface{ Close() error }, error){
		"named group": func(ctx context.Context, topic, group, reset string) (<-chan Message, interface{ Close() error }, error) {
			return p.Subscribe(ctx, topic, group, reset)
		},
		"session": func(ctx context.Context, topic, group, reset string) (<-chan Message, interface{ Close() error }, error) {
			return p.SubscribeSession(ctx, topic, group, reset)
		},
	} {
		group := "orders-ws-" + uuid.NewString()[:8]
		ch, closer, err := subscribe(context.Background(), c.topic, group, "earliest")
		if err != nil {
			t.Fatal(err)
		}
		next(t, ch)
		if err := p.js.DeleteConsumer(subjectToStream(c.topic), sanitizeName(group)); err != nil {
			t.Fatal(err)
		}
		waitClosed(t, ch, name+" without its consumer")
		closer.Close()
	}
}

// On a preprovisioned stream, named apart from the subject, a session's
// consumer is removed from that stream, and the session still ends when
// its consumer goes.
func TestJetStreamSessionOnASharedStream(t *testing.T) {
	p, prefix := jetStream(t, nil)
	name := "SHARED_" + prefix
	if _, err := p.js.AddStream(&nats.StreamConfig{
		Name: name, Subjects: []string{prefix + ".>"}, Storage: nats.MemoryStorage,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.js.DeleteStream(name) })
	topic := prefix + ".orders"
	produceFive(t, p, topic)

	group := "orders-sse-" + uuid.NewString()[:8]
	ch, closer, err := p.SubscribeSession(context.Background(), topic, group, "earliest")
	if err != nil {
		t.Fatal(err)
	}
	next(t, ch).Ack()
	closer.Close()
	waitClosed(t, ch, "session")
	if _, err := p.js.ConsumerInfo(name, sanitizeName(group)); !errors.Is(err, nats.ErrConsumerNotFound) {
		t.Fatalf("session consumer left on the shared stream: %v", err)
	}

	group = "orders-ws-" + uuid.NewString()[:8]
	ch, closer, err = p.SubscribeSession(context.Background(), topic, group, "earliest")
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	next(t, ch)
	if err := p.js.DeleteConsumer(name, sanitizeName(group)); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, ch, "session without its consumer")
}
