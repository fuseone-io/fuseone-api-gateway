// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/fuseone/event-gateway/internal/kafka"
	"github.com/fuseone/event-gateway/internal/model"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/zap"
)

// KafkaSettings tune the Kafka clients of every connection.
type KafkaSettings = kafka.Settings

// kafkaProvider publishes, runs the admin calls and pings with one client
// for its lifetime; consumers have their own. Close ends them all.
type kafkaProvider struct {
	conn     model.StreamConnection
	settings KafkaSettings
	client   *kgo.Client
	life     lifetime
	once     sync.Once
	logger   *zap.Logger
}

func newKafkaProvider(conn model.StreamConnection, settings KafkaSettings, logger *zap.Logger) (*kafkaProvider, error) {
	client, err := kafka.NewClient(model.KafkaConnectionFrom(conn), settings.ProducerOpts()...)
	if err != nil {
		return nil, fmt.Errorf("connect to kafka: %w", err)
	}
	logger.Info("kafka client created",
		zap.String("connection_id", conn.ID.String()), zap.Strings("brokers", conn.Brokers))
	return &kafkaProvider{conn: conn, settings: settings, client: client, life: newLifetime(), logger: logger}, nil
}

func (p *kafkaProvider) Type() string { return "kafka" }

// Ping asks the provider's client whether a broker answers.
func (p *kafkaProvider) Ping(ctx context.Context) error {
	ctx, done, err := p.life.bind(ctx)
	if err != nil {
		return err
	}
	defer done()
	return p.life.fail(p.client.Ping(ctx))
}

func (p *kafkaProvider) Publish(ctx context.Context, topic string, req PublishRequest) (*PublishResponse, error) {
	ctx, done, err := p.life.bind(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	resp, err := kafka.Produce(ctx, p.client, topic, kafka.ProduceRequest{
		Key:     req.Key,
		Value:   req.Value,
		Headers: req.Headers,
	})
	if err != nil {
		return nil, p.life.fail(err)
	}
	ts, _ := time.Parse(time.RFC3339, resp.Timestamp)
	return &PublishResponse{
		Partition: resp.Partition,
		Offset:    resp.Offset,
		Timestamp: ts,
	}, nil
}

// newConsumer opens a consumer with the provider's connection and settings.
func (p *kafkaProvider) newConsumer(commits kafka.Commits, topic, groupID, offsetReset string) (*kafka.StreamConsumer, error) {
	consumer, err := kafka.NewStreamConsumer(model.KafkaConnectionFrom(p.conn), p.settings, commits, topic, groupID, offsetReset, p.logger)
	if err != nil {
		return nil, fmt.Errorf("create kafka consumer: %w", err)
	}
	return consumer, nil
}

// FetchOnce polls up to maxMessages within timeout. The batch keeps its
// consumer, which commits nothing on its own, until Close.
func (p *kafkaProvider) FetchOnce(ctx context.Context, topic, groupID, offsetReset string, maxMessages int, timeout time.Duration) (*Batch, error) {
	bound, done, err := p.life.bind(ctx)
	if err != nil {
		return nil, err
	}
	consumer, err := p.newConsumer(kafka.CommitManual, topic, groupID, offsetReset)
	if err != nil {
		done()
		return nil, err
	}
	release := func() { consumer.Client().Close(); done() }

	tctx, cancel := context.WithTimeout(bound, timeout)
	defer cancel()
	var records []*kgo.Record
	for len(records) < maxMessages {
		fetches := consumer.Client().PollRecords(tctx, maxMessages-len(records))
		if tctx.Err() != nil {
			break
		}
		for _, e := range fetches.Errors() {
			p.logger.Warn("fetch error", zap.String("topic", e.Topic), zap.Int32("partition", e.Partition), zap.Error(e.Err))
		}
		records = append(records, fetches.Records()...)
	}
	if p.life.closed() {
		release()
		return nil, ErrClosed
	}

	msgs := make([]Message, len(records))
	for i, r := range records {
		msgs[i] = kgoRecordToMessage(r, topic)
	}
	return &Batch{
		Messages: msgs,
		commit: func(ctx context.Context) error {
			ctx, stop, err := p.life.bind(ctx)
			if err != nil {
				return err
			}
			defer stop()
			return p.life.fail(consumer.Commit(ctx, records))
		},
		close: release,
	}, nil
}

// Subscribe streams the topic to the group. The group's position follows
// the messages acknowledged, and is committed when the session ends.
func (p *kafkaProvider) Subscribe(ctx context.Context, topic, groupID, offsetReset string) (<-chan Message, io.Closer, error) {
	subCtx, cancel, err := p.life.bind(ctx)
	if err != nil {
		return nil, nil, err
	}
	consumer, err := p.newConsumer(kafka.CommitMarks, topic, groupID, offsetReset)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	go consumer.Start(subCtx)

	outCh := make(chan Message, 64)
	go func() {
		// outCh closes once the consumer stopped and committed, so a
		// reader that reconnects resumes after what it acknowledged.
		defer close(outCh)
		for rec := range consumer.Messages() {
			m := kgoRecordToMessage(rec, topic)
			m.ack = func() { consumer.Mark(rec) }
			select {
			case outCh <- m:
			case <-subCtx.Done():
				for range consumer.Messages() {
				}
				return
			}
		}
	}()

	return outCh, NewCloser(cancel), nil
}

// SubscribeSession is Subscribe: the group's offsets expire with the
// broker's offset retention.
func (p *kafkaProvider) SubscribeSession(ctx context.Context, topic, groupID, offsetReset string) (<-chan Message, io.Closer, error) {
	return p.Subscribe(ctx, topic, groupID, offsetReset)
}

func (p *kafkaProvider) ListGroups(ctx context.Context, topic, prefix string) ([]GroupInfo, error) {
	ctx, done, err := p.life.bind(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	kafkaGroups, err := kafka.NewAdminClient(p.client).ListConsumerGroups(ctx, prefix)
	if err != nil {
		return nil, p.life.fail(err)
	}
	return kafkaGroupsToStream(kafkaGroups), nil
}

func (p *kafkaProvider) DescribeGroup(ctx context.Context, topic, groupID string) (*GroupInfo, error) {
	ctx, done, err := p.life.bind(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	info, err := kafka.NewAdminClient(p.client).DescribeConsumerGroup(ctx, topic, groupID)
	if err != nil {
		return nil, p.life.fail(err)
	}
	g := kafkaGroupToStream(*info)
	return &g, nil
}

func (p *kafkaProvider) ResetGroup(ctx context.Context, topic, groupID, strategy string) error {
	ctx, done, err := p.life.bind(ctx)
	if err != nil {
		return err
	}
	defer done()
	return p.life.fail(kafka.NewAdminClient(p.client).ResetOffsets(ctx, topic, groupID, strategy))
}

// Close ends the provider's sessions and calls, then closes its client.
// Calling it again does nothing.
func (p *kafkaProvider) Close() error {
	p.once.Do(func() {
		p.life.stop()
		p.client.Close()
		p.logger.Info("kafka client closed", zap.String("connection_id", p.conn.ID.String()))
	})
	return nil
}

// --- helpers ---

func kgoRecordToMessage(r *kgo.Record, topic string) Message {
	h := make(map[string]string, len(r.Headers))
	for _, kh := range r.Headers {
		h[kh.Key] = string(kh.Value)
	}
	return Message{
		Key:       r.Key,
		Value:     r.Value,
		Headers:   h,
		Partition: r.Partition,
		Offset:    r.Offset,
		Timestamp: r.Timestamp,
		Topic:     topic,
	}
}

func kafkaGroupToStream(g kafka.ConsumerGroupInfo) GroupInfo {
	parts := make([]PartitionInfo, len(g.Partitions))
	for i, p := range g.Partitions {
		parts[i] = PartitionInfo{
			Partition:     p.Partition,
			CurrentOffset: p.Offset,
			LogEndOffset:  p.LogEnd,
			Lag:           p.Lag,
		}
	}
	return GroupInfo{
		GroupID:    g.GroupID,
		State:      g.State,
		Members:    g.Members,
		TotalLag:   g.TotalLag,
		Partitions: parts,
	}
}

func kafkaGroupsToStream(gs []kafka.ConsumerGroupInfo) []GroupInfo {
	out := make([]GroupInfo, len(gs))
	for i, g := range gs {
		out[i] = kafkaGroupToStream(g)
	}
	return out
}
