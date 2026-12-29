// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/metrics"
	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/repository"
)

// memOutbox records what the sender does with each delivery.
type memOutbox struct {
	mu      sync.Mutex
	sub     *model.WebhookSubscription
	queue   []repository.OutboxDelivery
	events  []string
	probe   bool
	retryAt time.Time
}

func (m *memOutbox) log(format string, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, fmt.Sprintf(format, args...))
}

func (m *memOutbox) got() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.events...)
}

func (m *memOutbox) ClaimDue(context.Context, int, time.Duration) ([]repository.OutboxDelivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.queue) == 0 {
		return nil, nil
	}
	d := m.queue[0]
	m.queue = m.queue[1:]
	return []repository.OutboxDelivery{d}, nil
}

func (m *memOutbox) GetSubscriptionByID(context.Context, uuid.UUID) (*model.WebhookSubscription, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sub == nil {
		return nil, pgx.ErrNoRows
	}
	s := *m.sub
	return &s, nil
}

func (m *memOutbox) MarkDelivered(_ context.Context, _ repository.OutboxDelivery, code int) error {
	m.log("delivered %d", code)
	return nil
}

func (m *memOutbox) MarkRetry(_ context.Context, _ repository.OutboxDelivery, code int, msg string, at time.Time) error {
	m.mu.Lock()
	m.retryAt = at
	m.mu.Unlock()
	m.log("retry %d %s", code, msg)
	return nil
}

func (m *memOutbox) MarkFailed(_ context.Context, _ repository.OutboxDelivery, code int, msg string) error {
	m.log("failed %d %s", code, msg)
	return nil
}

func (m *memOutbox) MarkSkipped(_ context.Context, _ repository.OutboxDelivery, reason string) error {
	m.log("skipped %s", reason)
	return nil
}

func (m *memOutbox) RecordFailure(context.Context, uuid.UUID) error {
	m.log("circuit failure")
	return nil
}

func (m *memOutbox) RecordSuccess(context.Context, uuid.UUID) error {
	m.log("circuit success")
	return nil
}

func (m *memOutbox) TryProbe(context.Context, uuid.UUID, time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.probe, nil
}

// sendOne runs the sender on one delivery with attempts made before.
func sendOne(t *testing.T, sub model.WebhookSubscription, attempts int, status int) (*memOutbox, *http.Request, []byte) {
	t.Helper()
	var (
		mu   sync.Mutex
		req  *http.Request
		body []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		req = r.Clone(context.Background())
		body = make([]byte, r.ContentLength)
		_, _ = r.Body.Read(body)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	sub.URL = srv.URL
	o := &memOutbox{sub: &sub, queue: []repository.OutboxDelivery{{
		ID: uuid.New(), SubscriptionID: sub.ID, EventApiID: sub.EventApiID,
		Attempts: attempts, Payload: []byte(`{"offset":7}`),
	}}}
	s := NewSender(o, metrics.NewCollector(), zap.NewNop())
	ds, _ := o.ClaimDue(context.Background(), 1, time.Minute)
	s.send(context.Background(), ds[0])
	mu.Lock()
	defer mu.Unlock()
	return o, req, body
}

func testSub() model.WebhookSubscription {
	return model.WebhookSubscription{
		ID: uuid.New(), EventApiID: uuid.New(), IsActive: true, CircuitStatus: "closed",
		Secret: "s3cret", Headers: map[string]string{"X-Team": "billing"},
		RetryPolicy: model.RetryPolicy{MaxAttempts: 3, BackoffSeconds: []int{10, 60}},
	}
}

func TestSenderDeliversWithSignatureAndHeaders(t *testing.T) {
	o, req, body := sendOne(t, testSub(), 0, http.StatusNoContent)
	if got := fmt.Sprint(o.got()); got != "[delivered 204 circuit success]" {
		t.Fatalf("events %s", got)
	}
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); req.Header.Get("X-Webhook-Signature-256") != want {
		t.Fatalf("signature %q, want %q", req.Header.Get("X-Webhook-Signature-256"), want)
	}
	if req.Header.Get("X-Team") != "billing" || req.Header.Get("X-Delivery-ID") == "" || string(body) != `{"offset":7}` {
		t.Fatalf("headers %v, body %s", req.Header, body)
	}
}

// MaxAttempts counts every attempt; the waits come from BackoffSeconds,
// the last repeating.
func TestSenderFollowsTheRetryPolicy(t *testing.T) {
	start := time.Now()
	o, _, _ := sendOne(t, testSub(), 0, http.StatusInternalServerError)
	if got := fmt.Sprint(o.got()); got != "[retry 500 HTTP 500]" {
		t.Fatalf("first attempt: %s", got)
	}
	if wait := o.retryAt.Sub(start); wait < 10*time.Second || wait > 11*time.Second {
		t.Fatalf("first wait %s, want 10s", wait)
	}
	o, _, _ = sendOne(t, testSub(), 1, http.StatusBadGateway)
	if wait := o.retryAt.Sub(start); wait < 60*time.Second || wait > 61*time.Second {
		t.Fatalf("second wait %s, want 60s", wait)
	}
	o, _, _ = sendOne(t, testSub(), 2, http.StatusInternalServerError)
	if got := fmt.Sprint(o.got()); got != "[failed 500 HTTP 500 circuit failure]" {
		t.Fatalf("third and last attempt: %s", got)
	}
}

func TestSenderSkipsWhatItMustNotSend(t *testing.T) {
	inactive := testSub()
	inactive.IsActive = false
	if o, req, _ := sendOne(t, inactive, 0, 200); fmt.Sprint(o.got()) != "[skipped subscription_inactive]" || req != nil {
		t.Fatalf("inactive: %v", o.got())
	}
	open := testSub()
	open.CircuitStatus = "open"
	if o, req, _ := sendOne(t, open, 0, 200); fmt.Sprint(o.got()) != "[skipped circuit_open]" || req != nil {
		t.Fatalf("open circuit: %v", o.got())
	}
}

// The probe through an open circuit closes it on success, and opens it
// again at once on failure, even with attempts left.
func TestSenderProbe(t *testing.T) {
	open := testSub()
	open.CircuitStatus = "open"
	run := func(status int) []string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		defer srv.Close()
		sub := open
		sub.URL = srv.URL
		o := &memOutbox{sub: &sub, probe: true, queue: []repository.OutboxDelivery{{ID: uuid.New(), SubscriptionID: sub.ID, Payload: []byte(`{}`)}}}
		s := NewSender(o, metrics.NewCollector(), zap.NewNop())
		ds, _ := o.ClaimDue(context.Background(), 1, time.Minute)
		s.send(context.Background(), ds[0])
		return o.got()
	}
	if got := fmt.Sprint(run(200)); got != "[delivered 200 circuit success]" {
		t.Fatalf("successful probe: %s", got)
	}
	if got := fmt.Sprint(run(500)); got != "[retry 500 HTTP 500 circuit failure]" {
		t.Fatalf("failed probe: %s", got)
	}
}

// A deleted subscription took its deliveries with it: nothing to record.
func TestSenderIgnoresDeletedSubscriptions(t *testing.T) {
	o := &memOutbox{queue: []repository.OutboxDelivery{{ID: uuid.New(), Payload: []byte(`{}`)}}}
	s := NewSender(o, metrics.NewCollector(), zap.NewNop())
	ds, _ := o.ClaimDue(context.Background(), 1, time.Minute)
	s.send(context.Background(), ds[0])
	if len(o.got()) != 0 {
		t.Fatalf("events %v", o.got())
	}
}

// Run sends what is due, and a Poke wakes it before its next poll.
func TestSenderRunWakesOnPoke(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()
	sub := testSub()
	sub.URL = srv.URL
	o := &memOutbox{sub: &sub}
	s := NewSender(o, metrics.NewCollector(), zap.NewNop())
	s.idle = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	time.Sleep(50 * time.Millisecond)

	o.mu.Lock()
	o.queue = append(o.queue, repository.OutboxDelivery{ID: uuid.New(), SubscriptionID: sub.ID, Payload: []byte(`{}`)})
	o.mu.Unlock()
	s.Poke()
	deadline := time.Now().Add(5 * time.Second)
	for len(o.got()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a poke did not wake the sender")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
}

// A delivery an older Event Gateway wrote during the upgrade has no body:
// it is ended, not sent empty.
func TestSenderSkipsDeliveriesWithoutABody(t *testing.T) {
	o, req, _ := func() (*memOutbox, *http.Request, []byte) {
		sub := testSub()
		var got *http.Request
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r }))
		defer srv.Close()
		sub.URL = srv.URL
		o := &memOutbox{sub: &sub}
		NewSender(o, metrics.NewCollector(), zap.NewNop()).send(context.Background(),
			repository.OutboxDelivery{ID: uuid.New(), SubscriptionID: sub.ID})
		return o, got, nil
	}()
	if fmt.Sprint(o.got()) != "[skipped no_payload]" || req != nil {
		t.Fatalf("events %v, request %v", o.got(), req)
	}
}

// Every attempt is timed; a delivery counts once, when it starts, and its
// result when it ends.
func TestSenderCountsAttempts(t *testing.T) {
	sub := testSub()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	sub.URL = srv.URL
	c := metrics.NewCollector()
	for attempts := range sub.RetryPolicy.MaxAttempts {
		o := &memOutbox{sub: &sub, queue: []repository.OutboxDelivery{{
			ID: uuid.New(), SubscriptionID: sub.ID, EventApiID: sub.EventApiID,
			Attempts: attempts, Payload: []byte(`{}`),
		}}}
		ds, _ := o.ClaimDue(context.Background(), 1, time.Minute)
		NewSender(o, c, zap.NewNop()).send(context.Background(), ds[0])
	}
	ctr := c.For(sub.EventApiID)
	if ctr.WebhookTotal.Load() != 1 || ctr.WebhookFailed.Load() != 1 || ctr.WebhookSuccess.Load() != 0 {
		t.Fatalf("started %d failed %d delivered %d", ctr.WebhookTotal.Load(), ctr.WebhookFailed.Load(), ctr.WebhookSuccess.Load())
	}
	rec := httptest.NewRecorder()
	metrics.Handler(c, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	want := fmt.Sprintf(`fuseone_event_gateway_webhook_attempt_duration_seconds_count{event_api_id="%s"} 3`, sub.EventApiID)
	if !strings.Contains(rec.Body.String(), want+"\n") {
		t.Fatalf("exposition lacks %q", want)
	}
}
