// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/fuseone/event-gateway/internal/brokertls"
	"github.com/fuseone/event-gateway/internal/model"
	nats "github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	"go.uber.org/zap"
)

// natsProvider implements StreamProvider for NATS Core and JetStream.
// Close ends its sessions and calls.
type natsProvider struct {
	conn   model.StreamConnection
	nc     *nats.Conn
	js     nats.JetStreamContext // non-nil only when NATSJetStream = true
	life   lifetime
	logger *zap.Logger
}

func newNATSProvider(conn model.StreamConnection, logger *zap.Logger) (*natsProvider, error) {
	opts := []nats.Option{
		nats.Name("fuseone-event-gateway"),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2 * time.Second),
	}

	if conn.NATSToken != nil && *conn.NATSToken != "" {
		opts = append(opts, nats.Token(*conn.NATSToken))
	}
	if conn.NATSNKeySeed != nil && *conn.NATSNKeySeed != "" {
		kp, err := nkeys.FromSeed([]byte(*conn.NATSNKeySeed))
		if err != nil {
			return nil, err
		}
		pubKey, err := kp.PublicKey()
		if err != nil {
			return nil, err
		}
		opts = append(opts, nats.Nkey(pubKey, func(nonce []byte) ([]byte, error) {
			return kp.Sign(nonce)
		}))
	}
	if conn.NATSCredentials != nil && *conn.NATSCredentials != "" {
		opts = append(opts, nats.UserCredentials(*conn.NATSCredentials))
	}

	serverURL := nats.DefaultURL
	if len(conn.NATSURLs) > 0 {
		serverURL = strings.Join(conn.NATSURLs, ",")
	}

	// TLS when the switch is on or a URL is tls://, verifying the server
	// against the connection's CA or the system's roots.
	material := brokertls.Material{CA: conn.TLSCACert, ClientCert: conn.TLSClientCert, ClientKey: conn.TLSClientKey}
	if conn.NATSTLS || hasTLSURL(conn.NATSURLs) {
		cfg, err := brokertls.Config(material)
		if err != nil {
			return nil, err
		}
		opts = append(opts, nats.Secure(cfg))
	} else if material.Any() {
		return nil, errors.New("TLS settings need the TLS switch or tls:// URLs")
	}

	nc, err := nats.Connect(serverURL, opts...)
	if err != nil {
		return nil, err
	}

	p := &natsProvider{conn: conn, nc: nc, life: newLifetime(), logger: logger}

	if conn.NATSJetStream {
		js, err := nc.JetStream()
		if err != nil {
			_ = nc.Drain()
			return nil, err
		}
		p.js = js
	}

	logger.Info("nats provider connected",
		zap.String("server", serverURL),
		zap.Bool("jetstream", conn.NATSJetStream),
	)
	return p, nil
}

func hasTLSURL(urls []string) bool {
	for _, u := range urls {
		if len(u) >= 6 && strings.EqualFold(u[:6], "tls://") {
			return true
		}
	}
	return false
}

func (p *natsProvider) Type() string { return "nats" }

// Publish sends a single message to a NATS subject.
func (p *natsProvider) Publish(ctx context.Context, topic string, req PublishRequest) (*PublishResponse, error) {
	ctx, done, err := p.life.bind(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	msg := &nats.Msg{
		Subject: topic,
		Data:    req.Value,
		Header:  nats.Header{},
	}
	for k, v := range req.Headers {
		msg.Header.Set(k, v)
	}
	if req.Key != nil {
		msg.Header.Set("Nats-Msg-Key", *req.Key)
	}

	now := time.Now().UTC()

	if p.js != nil {
		ack, err := p.js.PublishMsg(msg, nats.Context(ctx))
		if err != nil {
			return nil, p.life.fail(err)
		}
		return &PublishResponse{Partition: 0, Offset: int64(ack.Sequence), Timestamp: now}, nil
	}

	if err := p.nc.PublishMsg(msg); err != nil {
		return nil, p.life.fail(err)
	}
	return &PublishResponse{Partition: 0, Offset: -1, Timestamp: now}, nil
}

// FetchOnce pulls up to maxMessages within timeout. On JetStream the
// batch acknowledges its messages on Commit, and returns the rest to the
// group on Close.
func (p *natsProvider) FetchOnce(ctx context.Context, topic, groupID, offsetReset string, maxMessages int, timeout time.Duration) (*Batch, error) {
	ctx, done, err := p.life.bind(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if p.js != nil {
		return p.jsFetchOnce(ctx, topic, groupID, offsetReset, maxMessages, timeout)
	}
	msgs, err := p.coreFetchOnce(ctx, topic, groupID, timeout, maxMessages)
	if err != nil {
		return nil, err
	}
	return &Batch{Messages: msgs}, nil
}

// sessionConsumerIdle is how long the server keeps the consumer of a
// session without a group once nothing uses it, should the gateway stop
// before removing it.
const sessionConsumerIdle = time.Hour

// pullSubscribe binds a pull subscription to the group's durable
// consumer, creating the consumer first when it does not exist. Binding
// matters: nats.go deletes a consumer it created itself when the
// subscription ends, and the group's position with it. A session's
// consumer expires once idle.
func (p *natsProvider) pullSubscribe(topic, groupID, offsetReset string, session bool) (*nats.Subscription, error) {
	if err := p.ensureStream(topic); err != nil {
		return nil, err
	}
	streamName := subjectToStream(topic)
	durableName := sanitizeName(groupID)

	if _, err := p.js.ConsumerInfo(streamName, durableName); errors.Is(err, nats.ErrConsumerNotFound) {
		policy := nats.DeliverLastPolicy
		if offsetReset == "earliest" {
			policy = nats.DeliverAllPolicy
		}
		cfg := &nats.ConsumerConfig{
			Durable:       durableName,
			DeliverPolicy: policy,
			AckPolicy:     nats.AckExplicitPolicy,
			FilterSubject: topic,
		}
		if session {
			cfg.InactiveThreshold = sessionConsumerIdle
		}
		_, err = p.js.AddConsumer(streamName, cfg)
		// A session of the same group may have created it meanwhile.
		if err != nil && !errors.Is(err, nats.ErrConsumerNameAlreadyInUse) {
			if _, again := p.js.ConsumerInfo(streamName, durableName); again != nil {
				return nil, err
			}
		}
	} else if err != nil {
		return nil, err
	}
	return p.js.PullSubscribe(topic, durableName, nats.Bind(streamName, durableName))
}

func (p *natsProvider) jsFetchOnce(ctx context.Context, topic, groupID, offsetReset string, maxMessages int, timeout time.Duration) (*Batch, error) {
	sub, err := p.pullSubscribe(topic, groupID, offsetReset, false)
	if err != nil {
		return nil, err
	}

	msgs, err := sub.Fetch(maxMessages, nats.MaxWait(timeout))
	if err != nil && !errors.Is(err, nats.ErrTimeout) {
		_ = sub.Unsubscribe()
		return nil, p.life.fail(err)
	}

	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, natsMsgToMessage(m, topic))
	}
	var committed bool
	return &Batch{
		Messages: out,
		commit: func(ctx context.Context) error {
			ctx, stop, err := p.life.bind(ctx)
			if err != nil {
				return err
			}
			defer stop()
			for _, m := range msgs {
				if err := m.AckSync(nats.Context(ctx)); err != nil {
					return p.life.fail(err)
				}
			}
			committed = true
			return nil
		},
		close: func() {
			if !committed {
				for _, m := range msgs {
					_ = m.Nak()
				}
			}
			_ = sub.Unsubscribe()
		},
	}, nil
}

func (p *natsProvider) coreFetchOnce(ctx context.Context, topic, groupID string, timeout time.Duration, maxMessages int) ([]Message, error) {
	ch := make(chan *nats.Msg, maxMessages)
	sub, err := p.nc.QueueSubscribe(topic, sanitizeName(groupID), func(m *nats.Msg) {
		select {
		case ch <- m:
		default:
		}
	})
	if err != nil {
		return nil, err
	}
	defer sub.Unsubscribe()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var out []Message
	for len(out) < maxMessages {
		select {
		case m := <-ch:
			out = append(out, natsMsgToMessage(m, topic))
		case <-timer.C:
			return out, nil
		case <-ctx.Done():
			return out, nil
		}
	}
	return out, nil
}

// Subscribe opens a continuous message stream (SSE / WebSocket).
func (p *natsProvider) Subscribe(ctx context.Context, topic, groupID, offsetReset string) (<-chan Message, io.Closer, error) {
	return p.subscribe(ctx, topic, groupID, offsetReset, false)
}

// SubscribeSession is Subscribe for a session without a group. On
// JetStream its consumer is removed when the session ends.
func (p *natsProvider) SubscribeSession(ctx context.Context, topic, groupID, offsetReset string) (<-chan Message, io.Closer, error) {
	return p.subscribe(ctx, topic, groupID, offsetReset, true)
}

func (p *natsProvider) subscribe(ctx context.Context, topic, groupID, offsetReset string, session bool) (<-chan Message, io.Closer, error) {
	subCtx, cancel, err := p.life.bind(ctx)
	if err != nil {
		return nil, nil, err
	}
	outCh := make(chan Message, 64)

	if p.js != nil {
		sub, err := p.jsSubscribe(subCtx, topic, groupID, offsetReset, session, outCh)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		closer := NewCloser(func() {
			cancel()
			_ = sub.Drain()
		})
		return outCh, closer, nil
	}

	// Drain returns before the last callbacks do: outCh closes once
	// none is sending.
	var (
		sending sync.RWMutex
		ended   bool
	)
	sub, err := p.nc.QueueSubscribe(topic, sanitizeName(groupID), func(m *nats.Msg) {
		sending.RLock()
		defer sending.RUnlock()
		if ended {
			return
		}
		select {
		case outCh <- natsMsgToMessage(m, topic):
		case <-subCtx.Done():
		}
	})
	if err != nil {
		cancel()
		return nil, nil, err
	}

	// Close outCh when context is cancelled
	go func() {
		<-subCtx.Done()
		_ = sub.Drain()
		sending.Lock()
		ended = true
		close(outCh)
		sending.Unlock()
	}()

	closer := NewCloser(func() {
		cancel()
	})
	return outCh, closer, nil
}

func (p *natsProvider) jsSubscribe(ctx context.Context, topic, groupID, offsetReset string, session bool, outCh chan<- Message) (*nats.Subscription, error) {
	sub, err := p.pullSubscribe(topic, groupID, offsetReset, session)
	if err != nil {
		return nil, err
	}
	streamName, durableName := subjectToStream(topic), sanitizeName(groupID)

	// Messages handed out and not acknowledged go back to the group when
	// the session ends: at once, instead of after the ack wait. An ack
	// after that would acknowledge the redelivery, so it does nothing.
	// They go back in the order delivered, which the group then follows.
	var (
		mu      sync.Mutex
		pending []*nats.Msg // in delivery order, from the oldest not acknowledged
		acked   = make(map[*nats.Msg]bool)
		ended   bool
	)
	ackOf := func(m *nats.Msg) func() {
		return func() {
			mu.Lock()
			defer mu.Unlock()
			if ended {
				return
			}
			_ = m.Ack()
			acked[m] = true
			for len(pending) > 0 && acked[pending[0]] {
				delete(acked, pending[0])
				pending = pending[1:]
			}
		}
	}

	// Poll loop: fetch batches and push to outCh
	go func() {
		defer close(outCh)
		defer func() {
			mu.Lock()
			ended = true
			for _, m := range pending {
				if !acked[m] {
					_ = m.Nak()
				}
			}
			mu.Unlock()
			if session {
				p.deleteSessionConsumer(streamName, durableName)
			}
		}()
		for {
			// The fetch ends with the session, so the messages go back
			// before the stream closes.
			fetchCtx, cancelFetch := context.WithTimeout(ctx, 2*time.Second)
			msgs, err := sub.Fetch(10, nats.Context(fetchCtx))
			cancelFetch()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
					continue
				}
				// The consumer was removed: a group deleted or reset, or
				// a session's consumer that expired. The session ends.
				if errors.Is(err, nats.ErrConsumerDeleted) {
					return
				}
				// Other errors, a closed connection among them, come
				// back at once: wait before fetching again.
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				if _, err := p.js.ConsumerInfo(streamName, durableName, nats.Context(ctx)); errors.Is(err, nats.ErrConsumerNotFound) {
					return
				}
				continue
			}
			mu.Lock()
			pending = append(pending, msgs...)
			mu.Unlock()
			for _, m := range msgs {
				msg := natsMsgToMessage(m, topic)
				msg.ack = ackOf(m)
				select {
				case outCh <- msg:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	return sub, nil
}

// deleteSessionConsumer removes the consumer of a session that ended. If
// it cannot, the server removes it once idle.
func (p *natsProvider) deleteSessionConsumer(streamName, durableName string) {
	ctx, cancel := context.WithTimeout(p.life.ctx, 5*time.Second)
	defer cancel()
	err := p.js.DeleteConsumer(streamName, durableName, nats.Context(ctx))
	if err != nil && !errors.Is(err, nats.ErrConsumerNotFound) {
		p.logger.Debug("delete session consumer: the server removes it once idle",
			zap.String("stream", streamName), zap.String("consumer", durableName), zap.Error(err))
	}
}

// ListGroups returns durable consumers for the JetStream stream matching prefix.
// Returns ErrNotSupported for Core NATS.
func (p *natsProvider) ListGroups(ctx context.Context, topic, prefix string) ([]GroupInfo, error) {
	if p.life.closed() {
		return nil, ErrClosed
	}
	if p.js == nil {
		return nil, ErrNotSupported
	}
	streamName := subjectToStream(topic)

	var groups []GroupInfo
	for info := range p.js.Consumers(streamName) {
		if info != nil && strings.HasPrefix(info.Name, sanitizeName(prefix)) {
			groups = append(groups, natsConsumerToGroupInfo(info))
		}
	}
	return groups, nil
}

// DescribeGroup returns info about a single durable consumer.
func (p *natsProvider) DescribeGroup(ctx context.Context, topic, groupID string) (*GroupInfo, error) {
	if p.life.closed() {
		return nil, ErrClosed
	}
	if p.js == nil {
		return nil, ErrNotSupported
	}
	streamName := subjectToStream(topic)
	info, err := p.js.ConsumerInfo(streamName, sanitizeName(groupID))
	if err != nil {
		return nil, err
	}
	g := natsConsumerToGroupInfo(info)
	return &g, nil
}

// ResetGroup resets a JetStream consumer to "earliest" (DeliverAllPolicy) or "latest" (DeliverNewPolicy).
// Ping does a round trip to the server.
func (p *natsProvider) Ping(ctx context.Context) error {
	if p.life.closed() {
		return ErrClosed
	}
	if !p.nc.IsConnected() {
		return errors.New("nats: " + p.nc.Status().String())
	}
	return p.nc.FlushWithContext(ctx)
}

func (p *natsProvider) ResetGroup(ctx context.Context, topic, groupID, strategy string) error {
	if p.life.closed() {
		return ErrClosed
	}
	if p.js == nil {
		return ErrNotSupported
	}
	streamName := subjectToStream(topic)
	durableName := sanitizeName(groupID)

	// Delete and recreate with new deliver policy
	_ = p.js.DeleteConsumer(streamName, durableName)

	deliverPolicy := nats.DeliverNewPolicy
	if strategy == "earliest" {
		deliverPolicy = nats.DeliverAllPolicy
	}

	_, err := p.js.AddConsumer(streamName, &nats.ConsumerConfig{
		Durable:       durableName,
		DeliverPolicy: deliverPolicy,
		AckPolicy:     nats.AckExplicitPolicy,
		FilterSubject: topic,
	})
	return err
}

// Close ends the provider's sessions and calls, then closes its
// connection. Calling it again does nothing.
func (p *natsProvider) Close() error {
	p.life.stop()
	p.nc.Close()
	return nil
}

// --- helpers ---

func (p *natsProvider) ensureStream(subject string) error {
	if p.js == nil {
		return nil
	}
	streamName := subjectToStream(subject)
	_, err := p.js.StreamInfo(streamName)
	if err == nil {
		return nil // already exists
	}
	if !errors.Is(err, nats.ErrStreamNotFound) {
		return err
	}
	_, err = p.js.AddStream(&nats.StreamConfig{
		Name:      streamName,
		Subjects:  []string{subject},
		Retention: nats.LimitsPolicy,
		MaxAge:    7 * 24 * time.Hour,
		Storage:   nats.FileStorage,
		Replicas:  1,
	})
	return err
}

// subjectToStream converts a NATS subject to a valid stream name.
// orders.events → ORDERS_EVENTS
func subjectToStream(subject string) string {
	return strings.ToUpper(strings.ReplaceAll(subject, ".", "_"))
}

// sanitizeName replaces characters invalid for NATS durable/queue names with underscores.
func sanitizeName(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
}

func natsMsgToMessage(m *nats.Msg, topic string) Message {
	h := make(map[string]string)
	for k := range m.Header {
		h[k] = m.Header.Get(k)
	}
	var key []byte
	if k := m.Header.Get("Nats-Msg-Key"); k != "" {
		key = []byte(k)
		delete(h, "Nats-Msg-Key")
	}

	var seq int64 = -1
	if meta, err := m.Metadata(); err == nil {
		seq = int64(meta.Sequence.Stream)
	}

	return Message{
		Key:       key,
		Value:     m.Data,
		Headers:   h,
		Partition: 0,
		Offset:    seq,
		Timestamp: time.Now().UTC(),
		Topic:     topic,
	}
}

func natsConsumerToGroupInfo(info *nats.ConsumerInfo) GroupInfo {
	var lag int64
	if info.NumPending > 0 {
		lag = int64(info.NumPending)
	}
	// NumWaiting is the number of pull requests waiting (pull consumers).
	// Use it as a proxy for active members; minimum 1 when the consumer exists.
	members := info.NumWaiting
	if members == 0 {
		members = 1
	}
	return GroupInfo{
		GroupID:  info.Name,
		State:    "active",
		Members:  members,
		TotalLag: lag,
	}
}
