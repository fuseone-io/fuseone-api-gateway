// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	nats "github.com/nats-io/nats.go"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
)

// jetStream opens a JetStream provider with settings, on TEST_NATS_URL,
// and a subject of its own under prefix.
func jetStream(t *testing.T, settings *model.NATSStreamSettings) (*natsProvider, string) {
	t.Helper()
	url := os.Getenv("TEST_NATS_URL")
	if url == "" {
		t.Skip("TEST_NATS_URL not set")
	}
	p, err := newNATSProvider(model.StreamConnection{
		ID: uuid.New(), ConnectionType: "nats", NATSURLs: []string{url}, NATSJetStream: true,
		NATSStream: settings,
	}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p, fmt.Sprintf("jst%d", time.Now().UnixNano())
}

// dropStreams deletes the streams that hold subjects, when the test ends.
func dropStreams(t *testing.T, p *natsProvider, subjects ...string) {
	t.Cleanup(func() {
		for _, s := range subjects {
			if name, err := p.js.StreamNameBySubject(s); err == nil {
				_ = p.js.DeleteStream(name)
			}
		}
	})
}

func receive(t *testing.T, ch <-chan Message, n int) []string {
	t.Helper()
	var got []string
	for len(got) < n {
		select {
		case m, ok := <-ch:
			if !ok {
				t.Fatalf("the stream ended after %v", got)
			}
			got = append(got, string(m.Value))
			m.Ack()
		case <-time.After(5 * time.Second):
			t.Fatalf("received %v, want %d messages", got, n)
		}
	}
	return got
}

// Producing before anyone reads creates the stream, so the first message
// is kept for the readers that come later.
func TestJetStreamProduceBeforeAnyReader(t *testing.T) {
	p, subject := jetStream(t, nil)
	subject += ".orders"
	dropStreams(t, p, subject)
	ctx := context.Background()
	resp, err := p.Publish(ctx, subject, PublishRequest{Value: []byte(`{"n":1}`)})
	if err != nil {
		t.Fatalf("produce before any reader: %v", err)
	}
	if resp.Offset != 1 {
		t.Fatalf("offset %d, want sequence 1", resp.Offset)
	}
	info, err := p.js.StreamInfo(subjectToStream(subject))
	if err != nil {
		t.Fatal(err)
	}
	// Without settings, a new stream keeps messages 7 days on file.
	if c := info.Config; c.MaxAge != 7*24*time.Hour || c.Storage != nats.FileStorage || c.Replicas != 1 || c.Retention != nats.LimitsPolicy {
		t.Fatalf("stream config %+v", c)
	}
	b, err := p.FetchOnce(ctx, subject, "g-early", "earliest", 10, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if len(b.Messages) != 1 || string(b.Messages[0].Value) != `{"n":1}` {
		t.Fatalf("fetched %+v", b.Messages)
	}
}

// latest starts a new group at the messages produced after it, without
// the newest one stored before it.
func TestJetStreamLatestMeansNewMessagesOnly(t *testing.T) {
	p, subject := jetStream(t, nil)
	dropStreams(t, p, subject)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, v := range []string{`"old-1"`, `"old-2"`} {
		if _, err := p.Publish(ctx, subject, PublishRequest{Value: []byte(v)}); err != nil {
			t.Fatal(err)
		}
	}
	ch, closer, err := p.Subscribe(ctx, subject, "g-latest", "latest")
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	if _, err := p.Publish(ctx, subject, PublishRequest{Value: []byte(`"new"`)}); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, ch, 1); got[0] != `"new"` {
		t.Fatalf("latest received %v first, want only the new message", got)
	}
	select {
	case m := <-ch:
		t.Fatalf("then %s", m.Value)
	case <-time.After(300 * time.Millisecond):
	}
}

// A stream that already holds the subject is used as it is, whatever its
// name and settings, wildcards included.
func TestJetStreamUsesTheStreamThatHoldsTheSubject(t *testing.T) {
	p, prefix := jetStream(t, &model.NATSStreamSettings{Storage: "memory", Replicas: 1})
	name := "OPS_" + prefix
	if _, err := p.js.AddStream(&nats.StreamConfig{
		Name: name, Subjects: []string{prefix + ".>"}, Storage: nats.FileStorage, MaxAge: time.Hour,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.js.DeleteStream(name) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, closer, err := p.Subscribe(ctx, prefix+".*", "g-wild", "earliest")
	if err != nil {
		t.Fatalf("wildcard subject on an existing stream: %v", err)
	}
	defer closer.Close()
	for _, s := range []string{prefix + ".a", prefix + ".b"} {
		if _, err := p.Publish(ctx, s, PublishRequest{Value: []byte(`"` + s + `"`)}); err != nil {
			t.Fatal(err)
		}
	}
	if got := receive(t, ch, 2); len(got) != 2 {
		t.Fatalf("received %v", got)
	}
	info, err := p.js.StreamInfo(name)
	if err != nil {
		t.Fatal(err)
	}
	if info.Config.Storage != nats.FileStorage || info.Config.MaxAge != time.Hour {
		t.Fatalf("the existing stream changed: %+v", info.Config)
	}
	if _, err := p.js.StreamInfo(subjectToStream(prefix + ".a")); !errors.Is(err, nats.ErrStreamNotFound) {
		t.Fatalf("a second stream was created: %v", err)
	}
}

// A wildcard subject cannot be produced to, and the Event Gateway does not
// create a stream for one: an operator creates it.
func TestJetStreamWildcardSubjects(t *testing.T) {
	p, prefix := jetStream(t, nil)
	ctx := context.Background()
	if _, err := p.Publish(ctx, prefix+".*", PublishRequest{Value: []byte(`1`)}); !errors.Is(err, ErrWildcardSubject) {
		t.Fatalf("produce to a wildcard subject: %v", err)
	}
	if _, err := p.FetchOnce(ctx, prefix+".>", "g", "earliest", 1, time.Second); !errors.Is(err, ErrNoStream) {
		t.Fatalf("read a wildcard subject without a stream: %v", err)
	}
	if _, _, err := p.Subscribe(ctx, prefix+".*", "g", "earliest"); !errors.Is(err, ErrNoStream) {
		t.Fatalf("subscribe to a wildcard subject without a stream: %v", err)
	}
}

// The connection's stream settings apply to the streams the Event Gateway
// creates.
func TestJetStreamSettings(t *testing.T) {
	p, subject := jetStream(t, &model.NATSStreamSettings{
		Retention: "interest", Storage: "memory", Replicas: 1, MaxAgeSeconds: 3600,
	})
	dropStreams(t, p, subject)
	if _, err := p.Publish(context.Background(), subject, PublishRequest{Value: []byte(`1`)}); err != nil {
		t.Fatal(err)
	}
	info, err := p.js.StreamInfo(subjectToStream(subject))
	if err != nil {
		t.Fatal(err)
	}
	c := info.Config
	if c.Retention != nats.InterestPolicy || c.Storage != nats.MemoryStorage || c.Replicas != 1 || c.MaxAge != time.Hour {
		t.Fatalf("stream config %+v", c)
	}

	// No age limit.
	p2, subject2 := jetStream(t, &model.NATSStreamSettings{MaxAgeSeconds: 0, Storage: "file"})
	dropStreams(t, p2, subject2)
	if _, err := p2.Publish(context.Background(), subject2, PublishRequest{Value: []byte(`1`)}); err != nil {
		t.Fatal(err)
	}
	if info, err := p2.js.StreamInfo(subjectToStream(subject2)); err != nil || info.Config.MaxAge != 0 || info.Config.Retention != nats.LimitsPolicy {
		t.Fatalf("stream %+v (%v)", info, err)
	}
}

// A stream deleted while the Event Gateway runs is created again on the
// next produce.
func TestJetStreamStreamDeletedMeanwhile(t *testing.T) {
	p, subject := jetStream(t, nil)
	dropStreams(t, p, subject)
	ctx := context.Background()
	if _, err := p.Publish(ctx, subject, PublishRequest{Value: []byte(`1`)}); err != nil {
		t.Fatal(err)
	}
	if err := p.js.DeleteStream(subjectToStream(subject)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Publish(ctx, subject, PublishRequest{Value: []byte(`2`)}); err != nil {
		t.Fatalf("produce after the stream was deleted: %v", err)
	}
}

// A reader after the stream was deleted gets it created again too.
func TestJetStreamReadAfterTheStreamWasDeleted(t *testing.T) {
	p, subject := jetStream(t, nil)
	dropStreams(t, p, subject)
	ctx := context.Background()
	if _, err := p.Publish(ctx, subject, PublishRequest{Value: []byte(`1`)}); err != nil {
		t.Fatal(err)
	}
	if err := p.js.DeleteStream(subjectToStream(subject)); err != nil {
		t.Fatal(err)
	}
	b, err := p.FetchOnce(ctx, subject, "g", "earliest", 1, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("read after the stream was deleted: %v", err)
	}
	b.Close()
}

// A preprovisioned stream may cover more than one Event API's subject.
func TestJetStreamGroupsFollowTheFilterSubject(t *testing.T) {
	p, prefix := jetStream(t, nil)
	name := "SHARED_" + prefix
	if _, err := p.js.AddStream(&nats.StreamConfig{
		Name: name, Subjects: []string{prefix + ".>"}, Storage: nats.MemoryStorage,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.js.DeleteStream(name) })
	for _, suffix := range []string{"a", "b"} {
		sub, _, err := p.pullSubscribe(prefix+"."+suffix, "eg-"+suffix, "earliest", false)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Unsubscribe()
	}
	groups, err := p.ListGroups(context.Background(), prefix+".a", "eg-")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].GroupID != "eg-a" {
		t.Errorf("groups for subject a: %+v", groups)
	}
	ctx := context.Background()
	a, b := prefix+".a", prefix+".b"
	if _, err := p.DescribeGroup(ctx, a, "eg-b"); !errors.Is(err, ErrGroupNotFound) {
		t.Errorf("describe with a different filter: %v", err)
	}
	if err := p.ResetGroup(ctx, a, "eg-b", "latest"); !errors.Is(err, ErrGroupOfOtherSubject) {
		t.Errorf("reset with a different filter: %v", err)
	}
	if _, err := p.DescribeGroup(ctx, b, "eg-b"); err != nil {
		t.Errorf("original group is no longer available: %v", err)
	}
	if err := p.ResetGroup(ctx, a, "eg-a", "latest"); err != nil {
		t.Errorf("reset with the correct filter: %v", err)
	}
	if info, err := p.js.ConsumerInfo(name, "eg-b"); err != nil || info.Config.FilterSubject != b || info.Config.DeliverPolicy != nats.DeliverAllPolicy {
		t.Error("the other group's filter or delivery policy changed")
	}
}
