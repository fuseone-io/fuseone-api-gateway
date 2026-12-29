// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"fmt"
	"time"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/zap"
)

// Settings tune the Kafka clients. A zero field keeps the client's default.
type Settings struct {
	// MaxPollRecords caps the records a consumer takes from one poll.
	MaxPollRecords int
	// SessionTimeout and Heartbeat are the consumer group's.
	SessionTimeout time.Duration
	Heartbeat      time.Duration
	// MaxMessageBytes caps the record batch a producer sends.
	MaxMessageBytes int
}

// ProducerOpts are the producer options from s.
func (s Settings) ProducerOpts() []kgo.Opt {
	if s.MaxMessageBytes > 0 {
		return []kgo.Opt{kgo.ProducerBatchMaxBytes(int32(s.MaxMessageBytes))}
	}
	return nil
}

func (s Settings) consumerOpts() []kgo.Opt {
	var opts []kgo.Opt
	if s.SessionTimeout > 0 {
		opts = append(opts, kgo.SessionTimeout(s.SessionTimeout))
	}
	if s.Heartbeat > 0 {
		opts = append(opts, kgo.HeartbeatInterval(s.Heartbeat))
	}
	return opts
}

// StreamConsumer is a long-lived Kafka consumer that pushes messages to a channel.
type StreamConsumer struct {
	client   *kgo.Client
	topic    string
	maxPoll  int
	messages chan *kgo.Record
	logger   *zap.Logger
}

// NewStreamConsumer creates a consumer with its own dedicated client and consumer group.
func NewStreamConsumer(conn model.KafkaConnection, settings Settings, topic, groupID, offsetReset string, logger *zap.Logger) (*StreamConsumer, error) {
	offset := kgo.NewOffset().AtEnd()
	if offsetReset == "earliest" {
		offset = kgo.NewOffset().AtStart()
	}

	security, err := SecurityOpts(conn)
	if err != nil {
		return nil, err
	}
	opts := append([]kgo.Opt{
		kgo.SeedBrokers(conn.Brokers...),
		kgo.ConsumerGroup(groupID),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(offset),
		kgo.FetchMaxBytes(1 << 20), // 1MB
	}, settings.consumerOpts()...)
	opts = append(opts, security...)

	client, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("create stream consumer: %w", err)
	}

	return &StreamConsumer{
		client:   client,
		topic:    topic,
		maxPoll:  settings.MaxPollRecords,
		messages: make(chan *kgo.Record, 64),
		logger:   logger,
	}, nil
}

// Client is the consumer's own client.
func (sc *StreamConsumer) Client() *kgo.Client { return sc.client }

// MaxPollRecords is the most records one poll takes; 0 is no limit.
func (sc *StreamConsumer) MaxPollRecords() int { return sc.maxPoll }

// Start begins consuming and pushing records to the Messages channel.
// Blocks until context is cancelled, then closes the client.
func (sc *StreamConsumer) Start(ctx context.Context) {
	defer close(sc.messages)
	defer sc.client.Close()

	for {
		var fetches kgo.Fetches
		if sc.maxPoll > 0 {
			fetches = sc.client.PollRecords(ctx, sc.maxPoll)
		} else {
			fetches = sc.client.PollFetches(ctx)
		}
		if ctx.Err() != nil {
			return
		}

		errs := fetches.Errors()
		for _, e := range errs {
			sc.logger.Warn("fetch error",
				zap.String("topic", e.Topic),
				zap.Int32("partition", e.Partition),
				zap.Error(e.Err),
			)
		}

		fetches.EachRecord(func(r *kgo.Record) {
			select {
			case sc.messages <- r:
			case <-ctx.Done():
				return
			}
		})
	}
}

// Messages returns the channel of consumed records.
func (sc *StreamConsumer) Messages() <-chan *kgo.Record {
	return sc.messages
}
