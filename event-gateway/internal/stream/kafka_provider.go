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
func (p *kafkaProvider) newConsumer(topic, groupID, offsetReset string) (*kafka.StreamConsumer, error) {
	consumer, err := kafka.NewStreamConsumer(model.KafkaConnectionFrom(p.conn), p.settings, topic, groupID, offsetReset, p.logger)
	if err != nil {
		return nil, fmt.Errorf("create kafka consumer: %w", err)
	}
	return consumer, nil
}

func (p *kafkaProvider) FetchOnce(ctx context.Context, topic, groupID, offsetReset string, maxMessages int, timeout time.Duration) ([]Message, error) {
	ctx, done, err := p.life.bind(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	consumer, err := p.newConsumer(topic, groupID, offsetReset)
	if err != nil {
		return nil, err
	}

	go consumer.Start(tctx)

	var msgs []Message
	for {
		select {
		case rec, ok := <-consumer.Messages():
			if !ok {
				return msgs, nil
			}
			msgs = append(msgs, kgoRecordToMessage(rec, topic))
			if len(msgs) >= maxMessages {
				return msgs, nil
			}
		case <-tctx.Done():
			return msgs, nil
		}
	}
}

func (p *kafkaProvider) Subscribe(ctx context.Context, topic, groupID, offsetReset string) (<-chan Message, io.Closer, error) {
	subCtx, cancel, err := p.life.bind(ctx)
	if err != nil {
		return nil, nil, err
	}
	consumer, err := p.newConsumer(topic, groupID, offsetReset)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	go consumer.Start(subCtx)

	outCh := make(chan Message, 64)
	go func() {
		defer close(outCh)
		for rec := range consumer.Messages() {
			select {
			case outCh <- kgoRecordToMessage(rec, topic):
			case <-subCtx.Done():
				return
			}
		}
	}()

	return outCh, NewCloser(cancel), nil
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
