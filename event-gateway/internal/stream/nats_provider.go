// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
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
	// Publish routes by subject. Only that path can skip a repeated lookup.
	knownSubjects sync.Map
}

// ErrWildcardSubject: messages are produced to a subject without wildcards.
var ErrWildcardSubject = errors.New("cannot produce to a subject with wildcards (* or >)")

// ErrNoStream: no JetStream stream holds a wildcard subject, and the Event
// Gateway creates streams for plain subjects only.
var ErrNoStream = errors.New("no JetStream stream holds this subject: create one that does")

// ErrGroupNotFound: the Event API's subject has no group of that name.
var ErrGroupNotFound = errors.New("consumer group not found")

// ErrGroupOfOtherSubject: a stream holds several subjects, and the group's
// name is taken by a group of another subject.
var ErrGroupOfOtherSubject = errors.New("the group name is used by another subject of the stream: give each Event API its own consumer group prefix")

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
		kp, err := nkeys.FromSeed([]byte(strings.TrimSpace(*conn.NATSNKeySeed)))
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
		creds, err := natsUserCredentials(*conn.NATSCredentials)
		if err != nil {
			return nil, err
		}
		opts = append(opts, creds)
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
	if hasWildcard(topic) {
		return nil, ErrWildcardSubject
	}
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
		ack, err := p.jsPublish(ctx, msg)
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

// jsPublish stores the message in the stream that holds its subject,
// creating the stream first when there is none. A stream deleted since it
// was looked up is looked up, or created, again.
func (p *natsProvider) jsPublish(ctx context.Context, msg *nats.Msg) (*nats.PubAck, error) {
	if _, known := p.knownSubjects.Load(msg.Subject); !known {
		if _, err := p.streamFor(msg.Subject, true); err != nil {
			return nil, err
		}
	}
	ack, err := p.js.PublishMsg(msg, nats.Context(ctx))
	if errors.Is(err, nats.ErrNoStreamResponse) {
		p.knownSubjects.Delete(msg.Subject)
		if _, err := p.streamFor(msg.Subject, true); err != nil {
			return nil, err
		}
		ack, err = p.js.PublishMsg(msg, nats.Context(ctx))
	}
	return ack, err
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
// consumer expires once idle. Return the consumer so cleanup can check
// that the same consumer still exists on the same stream.
func (p *natsProvider) pullSubscribe(topic, groupID, offsetReset string, session bool) (*nats.Subscription, *nats.ConsumerInfo, error) {
	streamName, err := p.streamFor(topic, true)
	if err != nil {
		return nil, nil, err
	}
	durableName := sanitizeName(groupID)
	info, err := p.js.ConsumerInfo(streamName, durableName)
	if err == nil && session {
		// A session must never adopt and later delete an existing group.
		return nil, nil, nats.ErrConsumerNameAlreadyInUse
	}
	if errors.Is(err, nats.ErrConsumerNotFound) {
		policy := nats.DeliverNewPolicy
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
		info, err = p.js.AddConsumer(streamName, cfg)
		if err != nil && !session {
			// Another replica may have created the group in the meantime.
			if other, again := p.js.ConsumerInfo(streamName, durableName); again == nil {
				info, err = other, nil
			}
		}
	}
	if err != nil {
		return nil, nil, p.forgetStream(topic, err)
	}
	// Bind alone can accept a consumer with no filter or several filters.
	if !forSubject(info, topic) {
		return nil, nil, ErrGroupOfOtherSubject
	}
	if session && info.Config.InactiveThreshold != sessionConsumerIdle {
		return nil, nil, nats.ErrConsumerNameAlreadyInUse
	}
	sub, err := p.js.PullSubscribe(topic, durableName, nats.Bind(streamName, durableName))
	return sub, info, err
}

func (p *natsProvider) jsFetchOnce(ctx context.Context, topic, groupID, offsetReset string, maxMessages int, timeout time.Duration) (*Batch, error) {
	sub, _, err := p.pullSubscribe(topic, groupID, offsetReset, false)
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
	sub, consumer, err := p.pullSubscribe(topic, groupID, offsetReset, session)
	if err != nil {
		return nil, err
	}
	streamName, durableName := consumer.Stream, consumer.Name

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
				p.deleteSessionConsumer(consumer)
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

// A stream can hold many subjects. A durable created by this provider
// has exactly one filter, equal to the Event API's subject.
func forSubject(info *nats.ConsumerInfo, topic string) bool {
	return info != nil && info.Config.FilterSubject == topic && len(info.Config.FilterSubjects) == 0
}

// deleteSessionConsumer removes the consumer of a session that ended. If
// it cannot, the server removes it once idle.
func (p *natsProvider) deleteSessionConsumer(consumer *nats.ConsumerInfo) {
	ctx, cancel := context.WithTimeout(p.life.ctx, 5*time.Second)
	defer cancel()
	streamName, durableName := consumer.Stream, consumer.Name
	// A reset can replace a session consumer with a durable of the same name.
	current, err := p.js.ConsumerInfo(streamName, durableName, nats.Context(ctx))
	if err != nil || !current.Created.Equal(consumer.Created) ||
		current.Config.InactiveThreshold != sessionConsumerIdle || !forSubject(current, consumer.Config.FilterSubject) {
		return
	}
	err = p.js.DeleteConsumer(streamName, durableName, nats.Context(ctx))
	if err != nil && !errors.Is(err, nats.ErrConsumerNotFound) {
		p.logger.Debug("delete session consumer: the server removes it once idle",
			zap.String("stream", streamName), zap.String("consumer", durableName), zap.Error(err))
	}
}

// ListGroups returns the subject's durable consumers matching prefix.
// Returns ErrNotSupported for Core NATS.
func (p *natsProvider) ListGroups(ctx context.Context, topic, prefix string) ([]GroupInfo, error) {
	if p.life.closed() {
		return nil, ErrClosed
	}
	if p.js == nil {
		return nil, ErrNotSupported
	}
	streamName, err := p.streamFor(topic, false)
	if errors.Is(err, ErrNoStream) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var groups []GroupInfo
	for info := range p.js.Consumers(streamName) {
		if forSubject(info, topic) && strings.HasPrefix(info.Name, sanitizeName(prefix)) {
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
	streamName, err := p.streamFor(topic, false)
	if errors.Is(err, ErrNoStream) {
		return nil, ErrGroupNotFound
	}
	if err != nil {
		return nil, err
	}
	info, err := p.js.ConsumerInfo(streamName, sanitizeName(groupID))
	if errors.Is(err, nats.ErrConsumerNotFound) {
		return nil, ErrGroupNotFound
	}
	if err != nil {
		return nil, p.forgetStream(topic, err)
	}
	if !forSubject(info, topic) {
		return nil, ErrGroupNotFound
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
	streamName, err := p.streamFor(topic, true)
	if err != nil {
		return err
	}
	durableName := sanitizeName(groupID)

	// A durable name belongs to the stream, not just to the subject.
	info, lookupErr := p.js.ConsumerInfo(streamName, durableName)
	switch {
	case errors.Is(lookupErr, nats.ErrConsumerNotFound):
		// Create this subject's first consumer below.
	case lookupErr != nil:
		return p.forgetStream(topic, lookupErr)
	case !forSubject(info, topic):
		return ErrGroupOfOtherSubject
	default:
		if err := p.js.DeleteConsumer(streamName, durableName); err != nil {
			return p.forgetStream(topic, err)
		}
	}

	deliverPolicy := nats.DeliverNewPolicy
	if strategy == "earliest" {
		deliverPolicy = nats.DeliverAllPolicy
	}

	_, err = p.js.AddConsumer(streamName, &nats.ConsumerConfig{
		Durable:       durableName,
		DeliverPolicy: deliverPolicy,
		AckPolicy:     nats.AckExplicitPolicy,
		FilterSubject: topic,
	})
	return p.forgetStream(topic, err)
}

// forgetStream drops the stream looked up for topic when err says it is
// gone, so the next call looks it up again. It returns err.
func (p *natsProvider) forgetStream(topic string, err error) error {
	if errors.Is(err, nats.ErrStreamNotFound) {
		p.knownSubjects.Delete(topic)
	}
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

// streamFor names the stream that holds subject. Without one, it creates
// a stream for a plain subject when create is set, with the connection's
// settings; for a subject with wildcards it is ErrNoStream.
func (p *natsProvider) streamFor(subject string, create bool) (string, error) {
	// A subject can move while the old stream still exists and retains
	// its history. Bind and manage consumers on the current stream.
	name, err := p.js.StreamNameBySubject(subject)
	if errors.Is(err, nats.ErrNoMatchingStream) || errors.Is(err, nats.ErrStreamNotFound) {
		if hasWildcard(subject) || !create {
			return "", ErrNoStream
		}
		name, err = p.createStream(subject)
	}
	if err != nil {
		return "", err
	}
	p.knownSubjects.Store(subject, struct{}{})
	return name, nil
}

// createStream creates the stream of a plain subject. Another replica may
// create it at the same time: then its stream is used.
func (p *natsProvider) createStream(subject string) (string, error) {
	settings := p.conn.NATSStream
	if settings != nil && (settings.MaxAgeSeconds < 0 || settings.MaxAgeSeconds > math.MaxInt64/int64(time.Second)) {
		return "", errors.New("JetStream max_age_seconds is outside the supported duration range")
	}
	name := subjectToStream(subject)
	// Preserve existing names. For a path separator, a long name, or a
	// collision (a.b and a_b), derive a stable name from the exact subject.
	fallback := func() string { return fmt.Sprintf("FUSEONE_%X", sha256.Sum256([]byte(subject))) }
	if strings.ContainsAny(name, `/\`) || len(name) > 255 {
		name = fallback()
	}
	cfg := streamConfig(name, subject, settings)
	_, err := p.js.AddStream(&cfg)
	if errors.Is(err, nats.ErrStreamNameAlreadyInUse) && cfg.Name != fallback() {
		if actual, lookupErr := p.js.StreamNameBySubject(subject); lookupErr == nil {
			return actual, nil
		}
		cfg.Name = fallback()
		_, err = p.js.AddStream(&cfg)
	}
	if err != nil {
		if actual, again := p.js.StreamNameBySubject(subject); again == nil {
			return actual, nil
		}
		return "", fmt.Errorf("create JetStream stream %s for %s: %w", cfg.Name, subject, err)
	}
	p.logger.Info("created JetStream stream", zap.String("stream", cfg.Name), zap.String("subject", subject))
	return cfg.Name, nil
}

// streamConfig applies the connection's settings to a new stream. Without
// settings it keeps messages 7 days, on file, in one replica.
func streamConfig(name, subject string, set *model.NATSStreamSettings) nats.StreamConfig {
	cfg := nats.StreamConfig{
		Name:      name,
		Subjects:  []string{subject},
		Retention: nats.LimitsPolicy,
		MaxAge:    7 * 24 * time.Hour,
		Storage:   nats.FileStorage,
		Replicas:  1,
	}
	if set == nil {
		return cfg
	}
	if set.Retention == "interest" {
		cfg.Retention = nats.InterestPolicy
	}
	if set.Storage == "memory" {
		cfg.Storage = nats.MemoryStorage
	}
	if set.Replicas > 0 {
		cfg.Replicas = set.Replicas
	}
	cfg.MaxAge = time.Duration(set.MaxAgeSeconds) * time.Second
	return cfg
}

func hasWildcard(subject string) bool {
	return strings.ContainsAny(subject, "*>")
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

	// A JetStream message has its stream sequence and the time the
	// stream stored it; a Core NATS message, only the time it arrived.
	var seq int64 = -1
	at := time.Now().UTC()
	if meta, err := m.Metadata(); err == nil {
		seq = int64(meta.Sequence.Stream)
		at = meta.Timestamp.UTC()
	}

	return Message{
		Key:       key,
		Value:     m.Data,
		Headers:   h,
		Partition: 0,
		Offset:    seq,
		Timestamp: at,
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
