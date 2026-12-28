// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/service"
	"github.com/fuseone/event-gateway/internal/stream"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// apiSource is the configuration the engine follows.
type apiSource interface {
	ListWebhookEnabled() []repository.EventApiWithConnection
	GetByID(id uuid.UUID) (*repository.EventApiWithConnection, bool)
}

// subscriptionSource lists an Event API's active webhook subscriptions.
type subscriptionSource interface {
	ListActiveByEventApiID(ctx context.Context, eventApiID uuid.UUID) ([]model.WebhookSubscription, error)
}

// deliveryQueue records the deliveries the Sender sends.
type deliveryQueue interface {
	Enqueue(ctx context.Context, deliveries []repository.NewDelivery) error
}

const enqueueRetryMax = 5 * time.Second

// Engine manages webhook delivery for all active Event APIs.
// It runs one stream consumer per webhook-enabled Event API, and records
// each message as a delivery to each active webhook subscription before
// it acknowledges the message; the Sender sends them.
type Engine struct {
	apis   apiSource
	subs   subscriptionSource
	queue  deliveryQueue
	poke   func()
	logger *zap.Logger
	// retryMin is the first wait after a failed write.
	retryMin time.Duration

	// reconciling serializes the changes to workers; mu guards the map,
	// which a worker also updates when its stream ends.
	reconciling sync.Mutex
	mu          sync.Mutex
	workers     map[uuid.UUID]*worker // event_api_id → worker
}

// worker consumes an Event API's stream with the settings in spec.
type worker struct {
	spec workerSpec
	stop func()
}

// workerSpec is what a worker was started with: a change restarts it.
type workerSpec struct {
	provider    stream.StreamProvider
	topic       string
	groupID     string
	offsetReset string
}

func specOf(api *repository.EventApiWithConnection) workerSpec {
	return workerSpec{
		provider:    api.Provider,
		topic:       api.TopicName,
		groupID:     fmt.Sprintf("%s-webhook-%s", api.ConsumerGroupPrefix, api.ID.String()[:8]),
		offsetReset: api.AutoOffsetReset,
	}
}

func NewEngine(
	configMgr *service.ConfigManager,
	webhookRepo *repository.WebhookRepository,
	sender *Sender,
	logger *zap.Logger,
) *Engine {
	return newEngine(configMgr, webhookRepo, webhookRepo, sender.Poke, logger)
}

func newEngine(apis apiSource, subs subscriptionSource, queue deliveryQueue, poke func(), logger *zap.Logger) *Engine {
	if poke == nil {
		poke = func() {}
	}
	return &Engine{
		apis:     apis,
		subs:     subs,
		queue:    queue,
		poke:     poke,
		logger:   logger,
		retryMin: 100 * time.Millisecond,
		workers:  make(map[uuid.UUID]*worker),
	}
}

// Start initializes webhook consumers for all active Event APIs that have webhook_enabled=true.
// Blocks until ctx is cancelled.
func (e *Engine) Start(ctx context.Context) {
	e.logger.Info("webhook engine starting")
	e.reconcile(ctx)
	<-ctx.Done()
	e.stopAll()
	e.logger.Info("webhook engine stopped")
}

// OnConfigChanged is called after the configuration was reloaded. It
// starts, stops and restarts workers to match it. Workers stop with ctx.
func (e *Engine) OnConfigChanged(ctx context.Context) {
	e.reconcile(ctx)
}

// OnSubscriptionChanged is called when a webhook subscription changes.
// The payload is the event_api_id.
func (e *Engine) OnSubscriptionChanged(ctx context.Context, payload string) {
	id, err := uuid.Parse(payload)
	if err != nil {
		e.logger.Warn("invalid webhook subscription change payload", zap.String("payload", payload))
		return
	}

	e.reconciling.Lock()
	defer e.reconciling.Unlock()
	api, ok := e.apis.GetByID(id)
	if !ok || !api.WebhookEnabled {
		e.stopWorker(id)
		return
	}
	subs, err := e.subs.ListActiveByEventApiID(ctx, id)
	if err != nil {
		e.logger.Error("list webhook subscriptions", zap.Error(err))
		return
	}
	e.apply(ctx, api, len(subs) > 0)
}

// reconcile ensures a worker is running for each webhook-enabled Event API
// that has active subscriptions, with the Event API's current settings.
func (e *Engine) reconcile(ctx context.Context) {
	e.reconciling.Lock()
	defer e.reconciling.Unlock()
	apis := e.apis.ListWebhookEnabled()

	listed := make(map[uuid.UUID]bool, len(apis))
	for _, api := range apis {
		listed[api.ID] = true
	}
	e.mu.Lock()
	var gone []uuid.UUID
	for id := range e.workers {
		if !listed[id] {
			gone = append(gone, id)
		}
	}
	e.mu.Unlock()
	for _, id := range gone {
		e.stopWorker(id)
	}

	for i := range apis {
		api := &apis[i]
		subs, err := e.subs.ListActiveByEventApiID(ctx, api.ID)
		if err != nil {
			// Keep the worker as it is until a lookup answers.
			e.logger.Error("list subscriptions for reconcile", zap.Error(err), zap.String("slug", api.Slug))
			continue
		}
		e.apply(ctx, api, len(subs) > 0)
	}

	e.logger.Info("webhook engine reconciled", zap.Int("workers", e.running()))
}

// apply stops the Event API's worker when it is not wanted or its settings
// changed, and starts one when wanted. The caller holds e.reconciling.
func (e *Engine) apply(ctx context.Context, api *repository.EventApiWithConnection, want bool) {
	e.mu.Lock()
	w, running := e.workers[api.ID]
	e.mu.Unlock()
	if running && (!want || w.spec != specOf(api)) {
		e.stopWorker(api.ID)
		running = false
	}
	if want && !running {
		e.startWorker(ctx, api)
	}
}

// running counts the workers.
func (e *Engine) running() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.workers)
}

func (e *Engine) startWorker(parentCtx context.Context, api *repository.EventApiWithConnection) {
	spec := specOf(api)
	ctx, cancel := context.WithCancel(parentCtx)

	msgCh, closer, err := spec.provider.Subscribe(ctx, spec.topic, spec.groupID, spec.offsetReset)
	if err != nil {
		cancel()
		e.logger.Error("create webhook consumer", zap.Error(err), zap.String("slug", api.Slug))
		return
	}

	w := &worker{spec: spec, stop: func() { cancel(); closer.Close() }}
	e.mu.Lock()
	e.workers[api.ID] = w
	e.mu.Unlock()

	e.logger.Info("started webhook worker",
		zap.String("slug", api.Slug),
		zap.String("topic", spec.topic),
		zap.String("group_id", spec.groupID),
	)

	id, slug := api.ID, api.Slug
	go func() {
		// The stream ends when the worker stops or its provider closes;
		// a worker started in its place stays.
		defer func() {
			e.mu.Lock()
			if e.workers[id] == w {
				delete(e.workers, id)
			}
			e.mu.Unlock()
			cancel()
		}()

		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-msgCh:
				if !ok {
					return
				}
				if !e.record(ctx, id, slug, msg) {
					// Stopped before the deliveries were recorded: the
					// message comes again to the next worker.
					return
				}
				msg.Ack()
			}
		}
	}()
}

// record writes a message's deliveries, one per active subscription its
// filter lets through, retrying until the write succeeds. It reports
// false when ctx ended first.
func (e *Engine) record(ctx context.Context, eventApiID uuid.UUID, slug string, msg stream.Message) bool {
	wait := e.retryMin
	for {
		err := e.enqueue(ctx, eventApiID, slug, msg)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		e.logger.Error("record webhook deliveries", zap.Error(err),
			zap.String("slug", slug), zap.Int32("partition", msg.Partition), zap.Int64("offset", msg.Offset))
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		wait = min(2*wait, enqueueRetryMax)
	}
}

func (e *Engine) enqueue(ctx context.Context, eventApiID uuid.UUID, slug string, msg stream.Message) error {
	subs, err := e.subs.ListActiveByEventApiID(ctx, eventApiID)
	if err != nil {
		return fmt.Errorf("list subscriptions: %w", err)
	}
	var deliveries []repository.NewDelivery
	var body []byte
	for _, sub := range subs {
		if sub.FilterExpression != "" && !MatchesFilter(sub.FilterExpression, msg.Value) {
			continue
		}
		if body == nil {
			if body, err = payloadOf(msg, slug); err != nil {
				// Not a message the webhook body can carry: there is
				// nothing to retry.
				e.logger.Warn("webhook message dropped", zap.Error(err),
					zap.String("slug", slug), zap.Int32("partition", msg.Partition), zap.Int64("offset", msg.Offset))
				return nil
			}
		}
		var key []byte
		if len(msg.Key) > 0 {
			key = msg.Key
		}
		deliveries = append(deliveries, repository.NewDelivery{
			SubscriptionID: sub.ID,
			EventApiID:     eventApiID,
			Partition:      msg.Partition,
			Offset:         msg.Offset,
			OrderingKey:    key,
			Payload:        body,
		})
	}
	if len(deliveries) == 0 {
		return nil
	}
	if err := e.queue.Enqueue(ctx, deliveries); err != nil {
		return err
	}
	e.poke()
	return nil
}

func payloadOf(msg stream.Message, slug string) ([]byte, error) {
	payload := WebhookPayload{
		Key:       string(msg.Key),
		Value:     msg.Value,
		Partition: msg.Partition,
		Offset:    msg.Offset,
		Timestamp: msg.Timestamp.UTC().Format(time.RFC3339),
		Topic:     msg.Topic,
		Slug:      slug,
	}
	if len(msg.Value) == 0 {
		payload.Value = json.RawMessage("null")
	}
	if len(msg.Headers) > 0 {
		payload.Headers = msg.Headers
	}
	return json.Marshal(payload)
}

func (e *Engine) stopWorker(id uuid.UUID) {
	e.mu.Lock()
	w, ok := e.workers[id]
	delete(e.workers, id)
	e.mu.Unlock()
	if ok {
		w.stop()
		e.logger.Info("stopped webhook worker", zap.String("event_api_id", id.String()))
	}
}

func (e *Engine) stopAll() {
	e.mu.Lock()
	workers := e.workers
	e.workers = make(map[uuid.UUID]*worker)
	e.mu.Unlock()
	for _, w := range workers {
		w.stop()
	}
}
