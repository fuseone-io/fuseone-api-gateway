// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

// subscription is a Subscribe call on a fakeProvider.
type subscription struct {
	topic, group string
	closed       chan struct{}
	ch           chan stream.Message
}

type fakeProvider struct {
	mu   sync.Mutex
	subs []*subscription
}

func (f *fakeProvider) Type() string { return "kafka" }
func (f *fakeProvider) Publish(context.Context, string, stream.PublishRequest) (*stream.PublishResponse, error) {
	return nil, nil
}
func (f *fakeProvider) FetchOnce(context.Context, string, string, string, int, time.Duration) (*stream.Batch, error) {
	return &stream.Batch{}, nil
}
func (f *fakeProvider) Subscribe(ctx context.Context, topic, group, _ string) (<-chan stream.Message, io.Closer, error) {
	s := &subscription{topic: topic, group: group, closed: make(chan struct{}), ch: make(chan stream.Message)}
	f.mu.Lock()
	f.subs = append(f.subs, s)
	f.mu.Unlock()
	var once sync.Once
	return s.ch, stream.NewCloser(func() { once.Do(func() { close(s.closed) }) }), nil
}

func (f *fakeProvider) SubscribeSession(ctx context.Context, topic, group, offsetReset string) (<-chan stream.Message, io.Closer, error) {
	return f.Subscribe(ctx, topic, group, offsetReset)
}
func (f *fakeProvider) ListGroups(context.Context, string, string) ([]stream.GroupInfo, error) {
	return nil, nil
}
func (f *fakeProvider) DescribeGroup(context.Context, string, string) (*stream.GroupInfo, error) {
	return nil, nil
}
func (f *fakeProvider) ResetGroup(context.Context, string, string, string) error { return nil }
func (f *fakeProvider) Ping(context.Context) error                               { return nil }
func (f *fakeProvider) Close() error                                             { return nil }

func (f *fakeProvider) opened() []*subscription {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*subscription(nil), f.subs...)
}

// fakeAPIs is the configuration the engine reads.
type fakeAPIs struct {
	mu   sync.Mutex
	apis map[uuid.UUID]repository.EventApiWithConnection
}

func (f *fakeAPIs) put(api repository.EventApiWithConnection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.apis[api.ID] = api
}

func (f *fakeAPIs) remove(id uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.apis, id)
}

func (f *fakeAPIs) ListWebhookEnabled() []repository.EventApiWithConnection {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []repository.EventApiWithConnection
	for _, api := range f.apis {
		if api.WebhookEnabled {
			out = append(out, api)
		}
	}
	return out
}

func (f *fakeAPIs) GetByID(id uuid.UUID) (*repository.EventApiWithConnection, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	api, ok := f.apis[id]
	return &api, ok
}

// fakeSubs answers each Event API with list, or one subscription without
// it, or with err.
type fakeSubs struct {
	mu   sync.Mutex
	err  error
	list []model.WebhookSubscription
}

func (f *fakeSubs) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeSubs) ListActiveByEventApiID(context.Context, uuid.UUID) ([]model.WebhookSubscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if f.list != nil {
		return f.list, nil
	}
	return []model.WebhookSubscription{{ID: uuid.New()}}, nil
}

func isClosed(s *subscription) bool {
	select {
	case <-s.closed:
		return true
	case <-time.After(time.Second):
		return false
	}
}

func webhookAPI(provider stream.StreamProvider, topic string) repository.EventApiWithConnection {
	var api repository.EventApiWithConnection
	api.ID = uuid.New()
	api.Slug = "orders"
	api.TopicName = topic
	api.WebhookEnabled = true
	api.ConsumerGroupPrefix = "fo"
	api.AutoOffsetReset = "latest"
	api.Provider = provider
	return api
}

// Editing an Event API's topic, its connection (a new provider), its group
// prefix or its offset reset restarts its webhook worker; any other
// reload leaves the worker alone.
func TestWebhookWorkerFollowsItsEventAPI(t *testing.T) {
	apis := &fakeAPIs{apis: map[uuid.UUID]repository.EventApiWithConnection{}}
	subs := &fakeSubs{}
	e := newEngine(apis, subs, &fakeQueue{}, nil, zap.NewNop())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p1 := &fakeProvider{}
	api := webhookAPI(p1, "orders")
	apis.put(api)
	e.OnConfigChanged(ctx)
	e.OnConfigChanged(ctx)
	if got := p1.opened(); len(got) != 1 || got[0].topic != "orders" {
		t.Fatalf("subscriptions %+v, want one on orders", got)
	}
	first := p1.opened()[0]

	api.TopicName = "orders-v2"
	apis.put(api)
	e.OnConfigChanged(ctx)
	if !isClosed(first) {
		t.Fatal("topic change: the old worker kept consuming")
	}
	if got := p1.opened(); len(got) != 2 || got[1].topic != "orders-v2" {
		t.Fatalf("topic change: subscriptions %+v", got)
	}

	p2 := &fakeProvider{}
	api.Provider = p2
	apis.put(api)
	e.OnConfigChanged(ctx)
	if !isClosed(p1.opened()[1]) || len(p2.opened()) != 1 {
		t.Fatal("connection change: the worker did not move to the new provider")
	}

	api.ConsumerGroupPrefix = "fo2"
	apis.put(api)
	e.OnConfigChanged(ctx)
	if !isClosed(p2.opened()[0]) || len(p2.opened()) != 2 {
		t.Fatal("group change: the worker did not restart")
	}

	// A failing subscription lookup keeps the worker as it is.
	subs.fail(errors.New("database down"))
	e.OnConfigChanged(ctx)
	e.OnSubscriptionChanged(ctx, api.ID.String())
	select {
	case <-p2.opened()[1].closed:
		t.Fatal("a failed lookup stopped the worker")
	case <-time.After(50 * time.Millisecond):
	}
	subs.fail(nil)

	apis.remove(api.ID)
	e.OnConfigChanged(ctx)
	if !isClosed(p2.opened()[1]) {
		t.Fatal("removed Event API: the worker kept consuming")
	}
	if n := e.running(); n != 0 {
		t.Fatalf("%d workers left", n)
	}
}

// A subscription change restarts a worker whose Event API changed, and
// concurrent reloads start one worker per Event API.
func TestWebhookReloadsStartOneWorker(t *testing.T) {
	apis := &fakeAPIs{apis: map[uuid.UUID]repository.EventApiWithConnection{}}
	e := newEngine(apis, &fakeSubs{}, &fakeQueue{}, nil, zap.NewNop())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p := &fakeProvider{}
	api := webhookAPI(p, "orders")
	apis.put(api)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); e.OnConfigChanged(ctx) }()
		go func() { defer wg.Done(); e.OnSubscriptionChanged(ctx, api.ID.String()) }()
	}
	wg.Wait()
	if n := len(p.opened()); n != 1 {
		t.Fatalf("%d workers started for one Event API", n)
	}

	api.TopicName = "orders-v2"
	apis.put(api)
	e.OnSubscriptionChanged(ctx, api.ID.String())
	if got := p.opened(); len(got) != 2 || !isClosed(got[0]) || got[1].topic != "orders-v2" {
		t.Fatal("subscription change: the worker kept its old topic")
	}
}

// fakeQueue records what the engine enqueues, failing the first fails
// calls.
type fakeQueue struct {
	mu    sync.Mutex
	fails int
	calls int
	got   [][]repository.NewDelivery
}

func (q *fakeQueue) Enqueue(_ context.Context, ds []repository.NewDelivery) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls++
	if q.fails > 0 {
		q.fails--
		return errors.New("database down")
	}
	q.got = append(q.got, ds)
	return nil
}

func (q *fakeQueue) enqueued() [][]repository.NewDelivery {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([][]repository.NewDelivery(nil), q.got...)
}

// A message is acknowledged once its deliveries are recorded, one per
// subscription its filter lets through, and the sender is woken. A failed
// write is retried, and the message is not acknowledged meanwhile.
func TestWebhookEngineRecordsBeforeAcking(t *testing.T) {
	apis := &fakeAPIs{apis: map[uuid.UUID]repository.EventApiWithConnection{}}
	all, paid := uuid.New(), uuid.New()
	subs := &fakeSubs{list: []model.WebhookSubscription{
		{ID: all},
		{ID: paid, FilterExpression: `status == paid`},
	}}
	q := &fakeQueue{fails: 2}
	var pokes atomic.Int32
	e := newEngine(apis, subs, q, func() { pokes.Add(1) }, zap.NewNop())
	e.retryMin = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p := &fakeProvider{}
	api := webhookAPI(p, "orders")
	apis.put(api)
	e.OnConfigChanged(ctx)
	sub := p.opened()[0]

	acked := make(chan int64, 4)
	send := func(key string, offset int64, value string) {
		var k []byte
		if key != "" {
			k = []byte(key)
		}
		msg := stream.Message{Key: k, Value: []byte(value), Partition: 2, Offset: offset, Topic: "orders",
			Timestamp: time.Unix(1700000000, 0)}
		sub.ch <- msg.WithAck(func() { acked <- offset })
	}
	send("o-1", 10, `{"status":"paid"}`)
	select {
	case off := <-acked:
		if off != 10 {
			t.Fatalf("acked %d", off)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the message was not acknowledged after the write succeeded")
	}
	q.mu.Lock()
	calls := q.calls
	q.mu.Unlock()
	if calls != 3 {
		t.Fatalf("%d writes, want 2 failed and 1 that succeeded", calls)
	}
	got := q.enqueued()
	if len(got) != 1 || len(got[0]) != 2 {
		t.Fatalf("enqueued %+v, want one write of two deliveries", got)
	}
	for _, d := range got[0] {
		if d.EventApiID != api.ID || d.Partition != 2 || d.Offset != 10 || string(d.OrderingKey) != "o-1" {
			t.Fatalf("delivery %+v", d)
		}
		var body WebhookPayload
		if err := json.Unmarshal(d.Payload, &body); err != nil || body.Key != "o-1" || body.Slug != "orders" ||
			body.Topic != "orders" || string(body.Value) != `{"status":"paid"}` || body.Timestamp != "2023-11-14T22:13:20.000Z" {
			t.Fatalf("payload %s (%v)", d.Payload, err)
		}
	}
	if pokes.Load() != 1 {
		t.Fatalf("%d pokes, want 1", pokes.Load())
	}

	// Filtered out everywhere but one subscription; no key, no lane key.
	send("", 11, `{"status":"open"}`)
	if off := <-acked; off != 11 {
		t.Fatalf("acked %d", off)
	}
	got = q.enqueued()
	if len(got) != 2 || len(got[1]) != 1 || got[1][0].SubscriptionID != all || got[1][0].OrderingKey != nil {
		t.Fatalf("enqueued %+v", got)
	}
}

// A message no subscription takes is acknowledged without a write, and a
// worker that stops while the write fails leaves its message unacknowledged.
func TestWebhookEngineAcks(t *testing.T) {
	apis := &fakeAPIs{apis: map[uuid.UUID]repository.EventApiWithConnection{}}
	subs := &fakeSubs{list: []model.WebhookSubscription{{ID: uuid.New(), FilterExpression: `status == paid`}}}
	q := &fakeQueue{fails: 1 << 30}
	e := newEngine(apis, subs, q, nil, zap.NewNop())
	e.retryMin = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &fakeProvider{}
	api := webhookAPI(p, "orders")
	apis.put(api)
	e.OnConfigChanged(ctx)
	sub := p.opened()[0]

	acked := make(chan int64, 2)
	sub.ch <- stream.Message{Value: []byte(`{"status":"open"}`), Offset: 1}.WithAck(func() { acked <- 1 })
	if off := <-acked; off != 1 {
		t.Fatalf("acked %d", off)
	}
	q.mu.Lock()
	calls := q.calls
	q.mu.Unlock()
	if calls != 0 {
		t.Fatalf("%d writes for a message nobody takes", calls)
	}

	sub.ch <- stream.Message{Value: []byte(`{"status":"paid"}`), Offset: 2}.WithAck(func() { acked <- 2 })
	time.Sleep(20 * time.Millisecond)
	apis.remove(api.ID)
	e.OnConfigChanged(ctx)
	if !isClosed(sub) {
		t.Fatal("the worker did not stop")
	}
	select {
	case off := <-acked:
		t.Fatalf("acked %d without recording it", off)
	case <-time.After(100 * time.Millisecond):
	}
}

// A message without a value, such as a tombstone, is sent with a null
// value; a value of zero bytes, or one that is not JSON, in base64.
func TestWebhookPayloadValues(t *testing.T) {
	at := time.Date(2026, 12, 28, 10, 0, 0, 5e6, time.UTC)
	for v, want := range map[string]string{
		"":         `"value":"","encoding":"base64","partition"`,
		`{"a":1}`:  `"value":{"a":1},"partition"`,
		"not json": `"value":"bm90IGpzb24=","encoding":"base64","partition"`,
	} {
		body, err := payloadOf(stream.Message{Value: []byte(v), Timestamp: at, Topic: "t"}, "orders")
		if err != nil || !strings.Contains(string(body), want) ||
			!strings.Contains(string(body), `"timestamp":"2026-12-28T10:00:00.005Z","topic":"t","slug":"orders"`) {
			t.Errorf("value %q: %s (%v)", v, body, err)
		}
	}
	if body, err := payloadOf(stream.Message{}, "orders"); err != nil || !strings.Contains(string(body), `"value":null`) {
		t.Errorf("no value: %s (%v)", body, err)
	}
}
