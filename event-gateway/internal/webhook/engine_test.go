// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"errors"
	"io"
	"sync"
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
	s := &subscription{topic: topic, group: group, closed: make(chan struct{})}
	f.mu.Lock()
	f.subs = append(f.subs, s)
	f.mu.Unlock()
	ch := make(chan stream.Message)
	var once sync.Once
	return ch, stream.NewCloser(func() { once.Do(func() { close(s.closed) }) }), nil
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

// fakeSubs answers each Event API with one subscription, or with err.
type fakeSubs struct {
	mu  sync.Mutex
	err error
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
	e := newEngine(apis, subs, nil, zap.NewNop())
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
	e := newEngine(apis, &fakeSubs{}, nil, zap.NewNop())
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
