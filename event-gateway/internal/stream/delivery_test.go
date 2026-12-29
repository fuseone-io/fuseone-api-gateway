// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kfake"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
)

// deliveryCase is a provider with five messages, 0 to 4, on topic.
// ordered: redeliveries keep their order (Kafka; JetStream does not).
type deliveryCase struct {
	provider StreamProvider
	topic    string
	ordered  bool
}

func kafkaDelivery(t *testing.T) deliveryCase {
	t.Helper()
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
	t.Cleanup(func() { _ = p.Close() })
	produceFive(t, p, "orders")
	return deliveryCase{provider: p, topic: "orders", ordered: true}
}

// jetStreamDelivery needs a JetStream server: TEST_NATS_URL, such as
// nats://127.0.0.1:4222 from `docker run -p 4222:4222 nats:2-alpine -js`.
func jetStreamDelivery(t *testing.T) deliveryCase {
	t.Helper()
	url := os.Getenv("TEST_NATS_URL")
	if url == "" {
		t.Skip("TEST_NATS_URL not set")
	}
	subject := fmt.Sprintf("egtest.%d", time.Now().UnixNano())
	p, err := newNATSProvider(model.StreamConnection{
		ID: uuid.New(), ConnectionType: "nats", NATSURLs: []string{url}, NATSJetStream: true,
	}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.streamFor(subject, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = p.js.DeleteStream(subjectToStream(subject))
		_ = p.Close()
	})
	produceFive(t, p, subject)
	return deliveryCase{provider: p, topic: subject}
}

func produceFive(t *testing.T, p StreamProvider, topic string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for i := 0; i < 5; i++ {
		if _, err := p.Publish(ctx, topic, PublishRequest{Value: []byte(fmt.Sprintf(`{"n":%d}`, i))}); err != nil {
			t.Fatal(err)
		}
	}
}

func values(msgs []Message) []string {
	var out []string
	for _, m := range msgs {
		out = append(out, string(m.Value))
	}
	return out
}

func n(i int) string { return fmt.Sprintf(`{"n":%d}`, i) }

// next reads one message from ch, or fails.
func next(t *testing.T, ch <-chan Message) Message {
	t.Helper()
	select {
	case m, ok := <-ch:
		if !ok {
			t.Fatal("stream ended")
		}
		return m
	case <-time.After(15 * time.Second):
		t.Fatal("no message")
	}
	return Message{}
}

// A stream commits what its reader acknowledged, and only that: the next
// session of the group gets every message not acknowledged, and none of
// those that were.
func testStreamResumesAfterTheLastAck(t *testing.T, c deliveryCase) {
	group := "fo-sse-" + uuid.NewString()[:8]
	ch, closer, err := c.provider.Subscribe(context.Background(), c.topic, group, "earliest")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		m := next(t, ch)
		if string(m.Value) != n(i) {
			t.Fatalf("message %d: %s", i, m.Value)
		}
		if i < 2 {
			m.Ack()
		}
	}
	closer.Close()
	waitClosed(t, ch, "first session")

	ch, closer, err = c.provider.Subscribe(context.Background(), c.topic, group, "earliest")
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	var got []string
	for i := 0; i < 3; i++ {
		got = append(got, string(next(t, ch).Value))
	}
	if !c.ordered {
		sort.Strings(got)
	}
	if want := []string{n(2), n(3), n(4)}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("the next session got %v first, want %v: a message was lost or an acknowledged one repeated", got, want)
	}
	select {
	case m := <-ch:
		t.Fatalf("then %s", m.Value)
	case <-time.After(200 * time.Millisecond):
	}
}

// REST consume commits a batch only when told to: a batch released
// without a commit comes again.
func testFetchCommitsOnlyOnCommit(t *testing.T, c deliveryCase) {
	ctx := context.Background()
	group := "fo-rest-" + uuid.NewString()[:8]
	fetch := func(want ...string) *Batch {
		t.Helper()
		b, err := c.provider.FetchOnce(ctx, c.topic, group, "earliest", 2, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if got := values(b.Messages); fmt.Sprint(got) != fmt.Sprint(want) {
			b.Close()
			t.Fatalf("fetched %v, want %v", got, want)
		}
		return b
	}

	fetch(n(0), n(1)).Close()
	b := fetch(n(0), n(1))
	if err := b.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	b.Close()
	b = fetch(n(2), n(3))
	b.Close()
}

func TestKafkaStreamResumesAfterTheLastAck(t *testing.T) {
	testStreamResumesAfterTheLastAck(t, kafkaDelivery(t))
}

func TestKafkaFetchCommitsOnlyOnCommit(t *testing.T) {
	testFetchCommitsOnlyOnCommit(t, kafkaDelivery(t))
}

func TestJetStreamResumesAfterTheLastAck(t *testing.T) {
	testStreamResumesAfterTheLastAck(t, jetStreamDelivery(t))
}

func TestJetStreamFetchCommitsOnlyOnCommit(t *testing.T) {
	testFetchCommitsOnlyOnCommit(t, jetStreamDelivery(t))
}
