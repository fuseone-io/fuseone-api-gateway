// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/metrics"
	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/repository"
)

const (
	senderWorkers   = 8
	senderLease     = 2 * time.Minute
	senderIdlePoll  = time.Second
	circuitCooldown = 5 * time.Minute
	requestTimeout  = 30 * time.Second
	// A webhook's answer is not read: only enough of it to reuse the
	// connection.
	maxResponseDrain = 64 << 10

	reasonInactive    = "subscription_inactive"
	reasonCircuitOpen = "circuit_open"
	reasonNoPayload   = "no_payload"
)

// WebhookPayload is the JSON body POSTed to webhook URLs.
type WebhookPayload struct {
	Key       string            `json:"key"`
	Value     json.RawMessage   `json:"value"`
	Partition int32             `json:"partition"`
	Offset    int64             `json:"offset"`
	Timestamp string            `json:"timestamp"`
	Headers   map[string]string `json:"headers,omitempty"`
	Topic     string            `json:"topic"`
	Slug      string            `json:"slug"`
}

// outbox is what the sender needs from the delivery log.
type outbox interface {
	ClaimDue(ctx context.Context, limit int, lease time.Duration) ([]repository.OutboxDelivery, error)
	GetSubscriptionByID(ctx context.Context, id uuid.UUID) (*model.WebhookSubscription, error)
	MarkDelivered(ctx context.Context, d repository.OutboxDelivery, statusCode int) error
	MarkRetry(ctx context.Context, d repository.OutboxDelivery, statusCode int, errMsg string, at time.Time) error
	MarkFailed(ctx context.Context, d repository.OutboxDelivery, statusCode int, errMsg string) error
	MarkSkipped(ctx context.Context, d repository.OutboxDelivery, reason string) error
	RecordFailure(ctx context.Context, subID uuid.UUID) error
	RecordSuccess(ctx context.Context, subID uuid.UUID) error
	TryProbe(ctx context.Context, subID uuid.UUID, cooldown time.Duration) (bool, error)
}

// Sender sends the deliveries the engine records, from the delivery log:
// a delivery outlives a restart, and is sent by one replica at a time.
type Sender struct {
	out       outbox
	client    *http.Client
	collector *metrics.Collector
	logger    *zap.Logger
	idle      time.Duration
	wake      chan struct{}
}

func NewSender(out outbox, collector *metrics.Collector, logger *zap.Logger) *Sender {
	return &Sender{
		out: out,
		client: &http.Client{
			Timeout: requestTimeout,
			// The configured endpoint must acknowledge the POST itself.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		collector: collector,
		logger:    logger,
		idle:      senderIdlePoll,
		wake:      make(chan struct{}, senderWorkers),
	}
}

// Poke tells the sender that deliveries are due, before its next poll.
func (s *Sender) Poke() {
	for range senderWorkers {
		select {
		case s.wake <- struct{}{}:
		default:
			return
		}
	}
}

// Run sends due deliveries until ctx ends. A delivery being sent when it
// ends is left to its lease, and sent again after it.
func (s *Sender) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range senderWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.work(ctx)
		}()
	}
	wg.Wait()
}

func (s *Sender) work(ctx context.Context) {
	for ctx.Err() == nil {
		ds, err := s.out.ClaimDue(ctx, 1, senderLease)
		if err != nil && ctx.Err() == nil {
			s.logger.Warn("claim webhook deliveries", zap.Error(err))
		}
		if len(ds) == 0 {
			select {
			case <-ctx.Done():
			case <-s.wake:
			case <-time.After(s.idle):
			}
			continue
		}
		for _, d := range ds {
			s.send(ctx, d)
		}
	}
}

// send makes one attempt at a claimed delivery and records its outcome.
func (s *Sender) send(ctx context.Context, d repository.OutboxDelivery) {
	sub, err := s.out.GetSubscriptionByID(ctx, d.SubscriptionID)
	if errors.Is(err, pgx.ErrNoRows) {
		// The subscription was deleted, and its deliveries with it.
		return
	}
	if err != nil {
		s.logIfLive(ctx, "load webhook subscription", err, d)
		return
	}
	log := s.logger.With(zap.String("delivery_id", d.ID.String()), zap.String("subscription_id", sub.ID.String()))
	if d.Payload == nil {
		// Written by an older Event Gateway during an upgrade, which
		// keeps no body: it sends this one itself.
		s.record(ctx, log, "skip", s.out.MarkSkipped(ctx, d, reasonNoPayload))
		return
	}
	if !sub.IsActive {
		s.record(ctx, log, "skip", s.out.MarkSkipped(ctx, d, reasonInactive))
		return
	}
	probe := false
	if sub.CircuitStatus == "open" || sub.CircuitStatus == "half-open" {
		won, err := s.out.TryProbe(ctx, sub.ID, circuitCooldown)
		if err != nil {
			s.logIfLive(ctx, "webhook circuit probe", err, d)
			return
		}
		if !won {
			s.record(ctx, log, "skip", s.out.MarkSkipped(ctx, d, reasonCircuitOpen))
			return
		}
		probe = true
		log.Info("webhook circuit half-open, sending a probe")
	}

	ctr := s.collector.For(d.EventApiID)
	if d.Attempts == 0 {
		ctr.WebhookTotal.Add(1)
	}
	code, err := s.post(ctx, sub, d)
	if ctx.Err() != nil {
		// Shutting down: the lease brings the delivery back.
		return
	}
	if err == nil && code >= 200 && code < 300 {
		if !s.record(ctx, log, "mark delivered", s.out.MarkDelivered(ctx, d, code)) {
			return
		}
		ctr.WebhookSuccess.Add(1)
		s.record(ctx, log, "close circuit", s.out.RecordSuccess(ctx, sub.ID))
		return
	}
	msg := fmt.Sprintf("HTTP %d", code)
	if err != nil {
		msg = err.Error()
	}
	attempt := d.Attempts + 1
	policy := sub.RetryPolicy.Normalized()
	if attempt >= policy.MaxAttempts {
		if !s.record(ctx, log, "mark failed", s.out.MarkFailed(ctx, d, code, msg)) {
			return
		}
		ctr.WebhookFailed.Add(1)
		s.record(ctx, log, "count failure", s.out.RecordFailure(ctx, sub.ID))
		log.Warn("webhook delivery failed", zap.String("error", msg), zap.Int("attempts", attempt))
		return
	}
	if !s.record(ctx, log, "schedule retry", s.out.MarkRetry(ctx, d, code, msg, time.Now().Add(policy.Backoff(attempt)))) {
		return
	}
	if probe {
		// A failed probe opens the circuit again at once.
		s.record(ctx, log, "count failure", s.out.RecordFailure(ctx, sub.ID))
	}
}

// record logs a failed outbox write and reports whether it succeeded.
func (s *Sender) record(ctx context.Context, log *zap.Logger, what string, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, repository.ErrLeaseLost):
		log.Warn("webhook delivery: " + what + ": the delivery is no longer this sender's (taken by another after the lease ended, or removed); the result is not recorded")
	case ctx.Err() == nil:
		log.Error("webhook delivery: "+what, zap.Error(err))
	}
	return false
}

func (s *Sender) logIfLive(ctx context.Context, what string, err error, d repository.OutboxDelivery) {
	if ctx.Err() == nil {
		s.logger.Warn(what, zap.String("delivery_id", d.ID.String()), zap.Error(err))
	}
}

// post sends the delivery once. The subscription's headers go first, so
// the gateway's own headers win.
func (s *Sender) post(ctx context.Context, sub *model.WebhookSubscription, d repository.OutboxDelivery) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.URL, bytes.NewReader(d.Payload))
	if err != nil {
		return 0, fmt.Errorf("create request: %w", err)
	}
	for k, v := range sub.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "FuseOne-Event-Gateway/1.0")
	req.Header.Set("X-Delivery-ID", d.ID.String())
	req.Header.Set("X-Event-API-ID", sub.EventApiID.String())
	if sub.Secret != "" {
		mac := hmac.New(sha256.New, []byte(sub.Secret))
		mac.Write(d.Payload)
		req.Header.Set("X-Webhook-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	} else {
		req.Header.Del("X-Webhook-Signature-256")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDrain))
	return resp.StatusCode, nil
}
