// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"

	"github.com/fuseone/event-gateway/internal/handler"
	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/schema"
	"github.com/fuseone/event-gateway/internal/stream"
)

const testKey = "0123456789abcdef0123456789abcdef"

type fakeProvider struct {
	mu         sync.Mutex
	published  []stream.PublishRequest
	lastTopic  string
	subscribed int
}

func (p *fakeProvider) Type() string { return "kafka" }
func (p *fakeProvider) Publish(ctx context.Context, topic string, req stream.PublishRequest) (*stream.PublishResponse, error) {
	p.mu.Lock()
	p.published = append(p.published, req)
	p.lastTopic = topic
	p.mu.Unlock()
	return &stream.PublishResponse{Partition: 0, Offset: 7, Timestamp: time.Now()}, nil
}
func (p *fakeProvider) FetchOnce(ctx context.Context, topic, groupID, offsetReset string, max int, timeout time.Duration) (*stream.Batch, error) {
	return stream.NewBatch([]stream.Message{{Value: []byte(`{"n":1}`), Timestamp: time.Now()}}, nil, nil), nil
}
func (p *fakeProvider) Subscribe(ctx context.Context, topic, groupID, offsetReset string) (<-chan stream.Message, io.Closer, error) {
	p.mu.Lock()
	p.subscribed++
	p.mu.Unlock()
	ch := make(chan stream.Message, 1)
	ch <- stream.Message{Value: []byte(`{"n":1}`), Offset: 1, Timestamp: time.Now()}
	return ch, stream.NewCloser(func() {}), nil
}

func (p *fakeProvider) SubscribeSession(ctx context.Context, topic, group, offsetReset string) (<-chan stream.Message, io.Closer, error) {
	return p.Subscribe(ctx, topic, group, offsetReset)
}
func (p *fakeProvider) ListGroups(context.Context, string, string) ([]stream.GroupInfo, error) {
	return nil, nil
}
func (p *fakeProvider) DescribeGroup(context.Context, string, string) (*stream.GroupInfo, error) {
	return nil, nil
}
func (p *fakeProvider) ResetGroup(context.Context, string, string, string) error { return nil }
func (p *fakeProvider) Ping(context.Context) error                               { return nil }
func (p *fakeProvider) Close() error                                             { return nil }

func (p *fakeProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.published)
}

func (p *fakeProvider) subscriptions() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.subscribed
}

// lookup serves the Event APIs as the ConfigManager does: a change
// replaces an Event API, it never edits one in place.
type lookup struct {
	mu   sync.Mutex
	apis map[string]*repository.EventApiWithConnection
}

func (l *lookup) GetBySlug(slug string) (*repository.EventApiWithConnection, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	api, ok := l.apis[slug]
	return api, ok
}

type fixture struct {
	srv      *httptest.Server
	apis     *lookup
	access   *egmw.Access
	schemas  *schema.Validator
	provider *fakeProvider
	open     *repository.EventApiWithConnection
	orders   *repository.EventApiWithConnection
}

func newAPI(slug string, p stream.StreamProvider) *repository.EventApiWithConnection {
	api := &repository.EventApiWithConnection{Provider: p}
	api.ID = uuid.New()
	api.Slug = slug
	api.TopicName = slug
	api.Status = "active"
	api.RestProduce, api.RestConsume, api.SSEEnabled, api.WebsocketEnabled = true, true, true, true
	api.WebsocketPublish = true
	api.ConsumerGroupPrefix = "fo"
	api.AutoOffsetReset = "latest"
	return api
}

// newFixture serves two Event APIs: "open" without access rules, and
// "orders" where alice may produce and stream and bob may only consume.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{provider: &fakeProvider{}}
	f.open = newAPI("open", f.provider)
	f.orders = newAPI("orders", f.provider)
	f.access = egmw.NewAccess(testKey, zap.NewNop())
	f.access.Load([]model.EventApiPermission{
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "alice", CanProduce: true, CanStream: true},
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "bob", CanConsume: true},
	})
	f.apis = &lookup{apis: map[string]*repository.EventApiWithConnection{"open": f.open, "orders": f.orders}}
	f.schemas = schema.NewValidator(nil, zap.NewNop())
	r := newHTTPRouter()
	mountTopics(r, topicDeps{
		apis:              f.apis,
		access:            f.access,
		collector:         metrics.NewCollector(),
		validator:         f.schemas,
		sseKeepAliveMs:    15000,
		maxBody:           1 << 20,
		maxConsume:        1000,
		wsMaxMessageBytes: testWSLimit,
		logger:            zap.NewNop(),
	})
	f.srv = httptest.NewServer(r)
	t.Cleanup(f.srv.Close)
	return f
}

// caller is how a request reaches the Event Gateway.
type caller struct {
	key      bool
	consumer string
	// spoof sets the header the earlier version read.
	spoof string
}

var (
	anonymous = caller{key: true}
	direct    = caller{consumer: "alice"}
	alice     = caller{key: true, consumer: "alice"}
	bob       = caller{key: true, consumer: "bob"}
	mallory   = caller{key: true, consumer: "mallory"}
	spoofed   = caller{key: true, spoof: "alice"}
)

func (c caller) header() http.Header {
	h := http.Header{}
	if c.key {
		h.Set("X-Fuseone-Event-Gateway-Key", testKey)
	}
	if c.consumer != "" {
		h.Set("X-Consumer-Username", c.consumer)
	}
	if c.spoof != "" {
		h.Set("X-Consumer-Name", c.spoof)
	}
	return h
}

func (f *fixture) do(t *testing.T, c caller, method, path, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body))
	req.Header = c.header()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestRESTAndSSEAccess(t *testing.T) {
	f := newFixture(t)
	produce := func(slug string) (string, string, string) {
		return http.MethodPost, "/topics/" + slug + "/produce", `{"value":{"n":1}}`
	}
	consume := func(slug string) (string, string, string) {
		return http.MethodPost, "/topics/" + slug + "/consume", `{"group_id":"g","timeout_ms":10}`
	}
	sse := func(slug string) (string, string, string) {
		return http.MethodGet, "/topics/" + slug + "/stream", ""
	}
	type call func(string) (string, string, string)
	cases := []struct {
		name   string
		c      caller
		call   call
		slug   string
		status int
	}{
		{"produce open, anonymous", anonymous, produce, "open", http.StatusCreated},
		{"produce open, direct", direct, produce, "open", http.StatusUnauthorized},
		{"produce orders, alice", alice, produce, "orders", http.StatusCreated},
		{"produce orders, bob", bob, produce, "orders", http.StatusForbidden},
		{"produce orders, mallory", mallory, produce, "orders", http.StatusForbidden},
		{"produce orders, anonymous", anonymous, produce, "orders", http.StatusUnauthorized},
		{"produce orders, spoofed", spoofed, produce, "orders", http.StatusUnauthorized},
		{"produce orders, direct", direct, produce, "orders", http.StatusUnauthorized},
		{"consume orders, bob", bob, consume, "orders", http.StatusOK},
		{"consume orders, alice", alice, consume, "orders", http.StatusForbidden},
		{"consume orders, anonymous", anonymous, consume, "orders", http.StatusUnauthorized},
		{"consume orders, direct", direct, consume, "orders", http.StatusUnauthorized},
		{"stream orders, alice", alice, sse, "orders", http.StatusOK},
		{"stream orders, bob", bob, sse, "orders", http.StatusForbidden},
		{"stream orders, anonymous", anonymous, sse, "orders", http.StatusUnauthorized},
		{"stream orders, direct", direct, sse, "orders", http.StatusUnauthorized},
		{"stream open, anonymous", anonymous, sse, "open", http.StatusOK},
		{"unknown topic, direct", direct, produce, "nope", http.StatusUnauthorized},
		{"unknown topic, anonymous", anonymous, produce, "nope", http.StatusNotFound},
	}
	for _, c := range cases {
		method, path, body := c.call(c.slug)
		resp := f.do(t, c.c, method, path, body)
		if resp.StatusCode != c.status {
			b, _ := io.ReadAll(resp.Body)
			t.Errorf("%s: %d %s, want %d", c.name, resp.StatusCode, b, c.status)
			continue
		}
		if c.status >= 400 {
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("%s: error content type %q", c.name, ct)
			}
		}
		if method == http.MethodGet && c.status == http.StatusOK {
			line, err := bufio.NewReader(resp.Body).ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "id: ") {
				t.Errorf("%s: first SSE line %q, %v", c.name, line, err)
			}
		}
	}
	if n := f.provider.count(); n != 2 {
		t.Errorf("%d messages published, want 2 (open anonymous, orders alice)", n)
	}
}

func (f *fixture) dial(t *testing.T, c caller, slug string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	url := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/topics/" + slug + "/ws"
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: c.header()})
	if conn != nil {
		t.Cleanup(func() { conn.CloseNow() })
	}
	return conn, resp, err
}

func TestWebSocketAccess(t *testing.T) {
	f := newFixture(t)
	for name, tc := range map[string]struct {
		c      caller
		slug   string
		status int
	}{
		"bob may not stream":  {bob, "orders", http.StatusForbidden},
		"anonymous on orders": {anonymous, "orders", http.StatusUnauthorized},
		"direct":              {direct, "orders", http.StatusUnauthorized},
		"spoofed":             {spoofed, "orders", http.StatusUnauthorized},
	} {
		_, resp, err := f.dial(t, tc.c, tc.slug)
		if err == nil || resp == nil || resp.StatusCode != tc.status {
			code := 0
			if resp != nil {
				code = resp.StatusCode
			}
			t.Errorf("%s: %d (%v), want %d", name, code, err, tc.status)
		}
	}
}

type wsOut struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Offset  int64  `json:"offset"`
}

// readUntil reads messages until one of type typ, skipping the stream's.
func readUntil(t *testing.T, conn *websocket.Conn, typ string) wsOut {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		var m wsOut
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			t.Fatalf("waiting for %q: %v", typ, err)
		}
		if m.Type == typ {
			return m
		}
		if m.Type == "error" && typ != "error" {
			t.Fatalf("waiting for %q: error %q", typ, m.Message)
		}
	}
}

func publish(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, conn, map[string]any{"action": "publish", "value": json.RawMessage(`{"n":2}`)}); err != nil {
		t.Fatal(err)
	}
}

func TestWebSocketPublishFollowsCanProduce(t *testing.T) {
	f := newFixture(t)

	// alice may produce and stream.
	conn, _, err := f.dial(t, alice, "orders")
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "connected")
	publish(t, conn)
	readUntil(t, conn, "published")
	if n := f.provider.count(); n != 1 {
		t.Fatalf("%d published after alice", n)
	}

	// carol may stream only: her publish is refused, the session goes on.
	f.access.Load([]model.EventApiPermission{
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "alice", CanProduce: true, CanStream: true},
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "carol", CanStream: true},
	})
	carol := caller{key: true, consumer: "carol"}
	conn, _, err = f.dial(t, carol, "orders")
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "connected")
	publish(t, conn)
	m := readUntil(t, conn, "error")
	if !strings.Contains(m.Message, "produce not permitted") {
		t.Fatalf("refusal %q", m.Message)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, conn, map[string]string{"action": "ping"}); err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "pong")
	if n := f.provider.count(); n != 1 {
		t.Fatalf("%d published after carol, want 1", n)
	}

	// Taking alice's produce right away refuses her next publish on the
	// session she already has.
	conn, _, err = f.dial(t, alice, "orders")
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "connected")
	f.access.Load([]model.EventApiPermission{
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "alice", CanStream: true},
	})
	publish(t, conn)
	m = readUntil(t, conn, "error")
	if !strings.Contains(m.Message, "produce not permitted") {
		t.Fatalf("refusal after the change %q", m.Message)
	}
	if n := f.provider.count(); n != 1 {
		t.Fatalf("%d published after the change, want 1", n)
	}
}

func TestSSEEndsWhenStreamIsRevoked(t *testing.T) {
	f := newFixture(t)
	resp := f.do(t, alice, http.MethodGet, "/topics/orders/stream", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream: %d", resp.StatusCode)
	}
	// The provider leaves the channel open. Wait for the first event so
	// the test exercises an established stream.
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("first event: %v", err)
		}
		if line == "\n" {
			break
		}
	}
	f.access.Load([]model.EventApiPermission{
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "alice", CanProduce: true},
	})
	// The fixture's request deadline returns an error instead of EOF.
	if _, err := io.Copy(io.Discard, reader); err != nil {
		t.Fatalf("waiting for the Event Gateway to end the SSE stream: %v", err)
	}
}

// A WebSocket session ends when the consumer may no longer stream.
func TestWebSocketEndsWhenStreamIsRevoked(t *testing.T) {
	f := newFixture(t)
	conn, _, err := f.dial(t, alice, "orders")
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "connected")
	f.access.Load(nil) // no rules: still open to alice
	f.access.Load([]model.EventApiPermission{
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "bob", CanStream: true},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatal("session still open after the right to stream was removed")
			}
			return
		}
	}
}

// Signals during a reload make one more reload, not one each.
func TestCoalesceRunsOncePerBurst(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	runs := 0
	gate := make(chan struct{})
	signal := coalesce(ctx, func() {
		mu.Lock()
		runs++
		first := runs == 1
		mu.Unlock()
		if first {
			<-gate
		}
	})
	signal()
	time.Sleep(20 * time.Millisecond) // the first run is waiting on gate
	for i := 0; i < 100; i++ {
		signal()
	}
	close(gate)
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := runs
		mu.Unlock()
		if n == 2 {
			break
		}
		if n > 2 || time.Now().After(deadline) {
			t.Fatalf("%d runs, want 2", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if runs != 2 {
		t.Fatalf("%d runs, want 2", runs)
	}
}

// Every operational endpoint takes the backend's token and nothing else;
// the probes need none.
func TestOperationalEndpointsNeedTheToken(t *testing.T) {
	token := strings.Repeat("t", 32)
	reached := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }
	r := newHTTPRouter()
	mountOps(r, opsDeps{
		token: token,
		health: handler.NewHealth(handler.HealthDeps{
			DB:          okPinger{},
			RulesLoaded: func() bool { return true },
			EventAPIs:   func() []repository.EventApiWithConnection { return nil },
		}),
		reload:     reached,
		listGroups: reached, describeGroup: reached, resetGroup: reached,
		logger: zap.NewNop(),
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	call := func(method, path, auth string) int {
		req, _ := http.NewRequest(method, srv.URL+path, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if strings.HasSuffix(auth, "key") {
			req.Header.Set("X-Fuseone-Event-Gateway-Key", testKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	id := uuid.New().String()
	for _, ep := range []struct{ method, path string }{
		{http.MethodPost, "/internal/reload"},
		{http.MethodGet, "/internal/event-apis/" + id + "/consumer-groups"},
		{http.MethodGet, "/internal/event-apis/" + id + "/consumer-groups/g1"},
		{http.MethodPost, "/internal/event-apis/" + id + "/consumer-groups/g1/reset"},
	} {
		if got := call(ep.method, ep.path, "Bearer "+token); got != http.StatusNoContent {
			t.Errorf("%s %s with the token: %d", ep.method, ep.path, got)
		}
		for name, auth := range map[string]string{
			"no token":    "",
			"wrong token": "Bearer " + strings.Repeat("x", 32),
			"gateway key": "Bearer " + testKey,
			"key header":  "with the gateway key",
		} {
			if got := call(ep.method, ep.path, auth); got != http.StatusUnauthorized {
				t.Errorf("%s %s, %s: %d", ep.method, ep.path, name, got)
			}
		}
	}
	for _, path := range []string{"/health", "/health/live"} {
		if got := call(http.MethodGet, path, ""); got != http.StatusOK {
			t.Errorf("%s: %d", path, got)
		}
	}
}

type okPinger struct{}

func (okPinger) Ping(context.Context) error { return nil }

// The Prometheus metrics have a listener of their own, without
// authentication; the main listener does not serve them.
func TestMetricsListener(t *testing.T) {
	c := metrics.NewCollector()
	c.For(uuid.New()).ProduceTotal.Add(1)
	srv := httptest.NewServer(metricsRouter(c, func() []metrics.APIInfo { return nil }))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "fuseone_event_gateway_produce_requests_total{") {
		t.Fatalf("/metrics: %d %s", resp.StatusCode, body)
	}
	for _, path := range []string{"/", "/internal/metrics", "/topics/orders/produce"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("metrics listener %s: %d", path, resp.StatusCode)
		}
	}

	r := newHTTPRouter()
	mountOps(r, opsDeps{token: strings.Repeat("t", 32), health: handler.NewHealth(handler.HealthDeps{
		DB: okPinger{}, RulesLoaded: func() bool { return true },
		EventAPIs: func() []repository.EventApiWithConnection { return nil },
	}), logger: zap.NewNop()})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("main listener /metrics: %d", rec.Code)
	}
}

func TestAPIInfos(t *testing.T) {
	api := repository.EventApiWithConnection{}
	api.ID, api.Slug, api.Connection.ConnectionType = uuid.New(), "orders", "nats"
	got := apiInfos(func() []repository.EventApiWithConnection { return []repository.EventApiWithConnection{api} })()
	if len(got) != 1 || got[0] != (metrics.APIInfo{ID: api.ID, Slug: "orders", ConnectionType: "nats"}) {
		t.Fatalf("%+v", got)
	}
}
