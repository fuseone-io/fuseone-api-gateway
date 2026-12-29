// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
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

// Commits says when a consumer commits its group's position.
type Commits int

const (
	// CommitMarks commits the records marked with Mark, every few seconds
	// and when the consumer stops.
	CommitMarks Commits = iota
	// CommitManual commits only on Commit.
	CommitManual
)

// commitOnStop bounds the last commit of a stopping consumer.
const commitOnStop = 5 * time.Second

// StreamConsumer is a long-lived Kafka consumer that pushes messages to a channel.
type StreamConsumer struct {
	client   *kgo.Client
	topic    string
	maxPoll  int
	commits  Commits
	messages chan *kgo.Record
	logger   *zap.Logger
}

// NewStreamConsumer creates a consumer with its own dedicated client and consumer group.
func NewStreamConsumer(conn model.KafkaConnection, settings Settings, commits Commits, topic, groupID, offsetReset string, logger *zap.Logger) (*StreamConsumer, error) {
	offset := kgo.NewOffset().AtEnd()
	if offsetReset == "earliest" {
		offset = kgo.NewOffset().AtStart()
	}

	security, err := SecurityOpts(conn)
	if err != nil {
		return nil, err
	}
	// The group's callbacks start once the client exists.
	var client *kgo.Client
	created := make(chan struct{})
	opts := append([]kgo.Opt{
		kgo.SeedBrokers(conn.Brokers...),
		kgo.ConsumerGroup(groupID),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(offset),
		kgo.AdjustFetchOffsetsFn(func(ctx context.Context, offsets map[string]map[int32]kgo.Offset) (map[string]map[int32]kgo.Offset, error) {
			select {
			case <-created:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return pinStart(ctx, client, topic, offsetReset == "earliest", offsets)
		}),
		kgo.FetchMaxBytes(1 << 20), // 1MB
	}, settings.consumerOpts()...)
	if commits == CommitManual {
		opts = append(opts, kgo.DisableAutoCommit())
	} else {
		opts = append(opts, kgo.AutoCommitMarks())
	}
	opts = append(opts, security...)

	client, err = kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("create stream consumer: %w", err)
	}
	close(created)

	return &StreamConsumer{
		client:   client,
		topic:    topic,
		maxPoll:  settings.MaxPollRecords,
		commits:  commits,
		messages: make(chan *kgo.Record, 64),
		logger:   logger,
	}, nil
}

// pinStart commits the position the reset policy gives now, in the
// partitions where the group has none, and starts there. Otherwise a
// reader that leaves before acknowledging anything starts again, on its
// return, from the partition's end at that time, past what was written
// meanwhile.
func pinStart(ctx context.Context, client *kgo.Client, topic string, atStart bool, offsets map[string]map[int32]kgo.Offset) (map[string]map[int32]kgo.Offset, error) {
	var unset []int32
	for partition, o := range offsets[topic] {
		if o.EpochOffset().Offset < 0 {
			unset = append(unset, partition)
		}
	}
	if len(unset) == 0 {
		return offsets, nil
	}

	list := kadm.NewClient(client).ListEndOffsets
	if atStart {
		list = kadm.NewClient(client).ListStartOffsets
	}
	listed, err := list(ctx, topic)
	if err != nil {
		return nil, fmt.Errorf("list the start offsets of %s: %w", topic, err)
	}
	start := make(map[int32]kgo.EpochOffset, len(unset))
	for _, partition := range unset {
		l, ok := listed.Lookup(topic, partition)
		if !ok {
			return nil, fmt.Errorf("no start offset for %s partition %d", topic, partition)
		}
		if l.Err != nil {
			return nil, fmt.Errorf("list the start offset of %s partition %d: %w", topic, partition, l.Err)
		}
		start[partition] = kgo.EpochOffset{Epoch: l.LeaderEpoch, Offset: l.Offset}
	}

	commitErr := errors.New("commit the start offsets: no answer")
	client.CommitOffsetsSync(ctx, map[string]map[int32]kgo.EpochOffset{topic: start},
		func(_ *kgo.Client, _ *kmsg.OffsetCommitRequest, resp *kmsg.OffsetCommitResponse, err error) {
			if err != nil {
				commitErr = fmt.Errorf("commit the start offsets: %w", err)
				return
			}
			commitErr = nil
			for _, t := range resp.Topics {
				for _, p := range t.Partitions {
					if err := kerr.ErrorForCode(p.ErrorCode); err != nil {
						commitErr = fmt.Errorf("commit the start offset of %s partition %d: %w", t.Topic, p.Partition, err)
						return
					}
				}
			}
		})
	if commitErr != nil {
		return nil, commitErr
	}
	for partition, eo := range start {
		offsets[topic][partition] = kgo.NewOffset().At(eo.Offset).WithEpoch(eo.Epoch)
	}
	return offsets, nil
}

// Client is the consumer's own client.
func (sc *StreamConsumer) Client() *kgo.Client { return sc.client }

// MaxPollRecords is the most records one poll takes; 0 is no limit.
func (sc *StreamConsumer) MaxPollRecords() int { return sc.maxPoll }

// Mark records r as delivered: a CommitMarks consumer commits it.
func (sc *StreamConsumer) Mark(r *kgo.Record) { sc.client.MarkCommitRecords(r) }

// Commit commits the group's position past records, which must come from
// this consumer.
func (sc *StreamConsumer) Commit(ctx context.Context, records []*kgo.Record) error {
	return sc.client.CommitRecords(ctx, records...)
}

// Start begins consuming and pushing records to the Messages channel.
// Blocks until context is cancelled, then commits what was marked and
// closes the client.
func (sc *StreamConsumer) Start(ctx context.Context) {
	defer close(sc.messages)
	defer sc.client.Close()
	defer sc.commitMarks()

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

func (sc *StreamConsumer) commitMarks() {
	if sc.commits != CommitMarks {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), commitOnStop)
	defer cancel()
	if err := sc.client.CommitMarkedOffsets(ctx); err != nil {
		sc.logger.Warn("commit delivered offsets", zap.String("topic", sc.topic), zap.Error(err))
	}
}

// Messages returns the channel of consumed records.
func (sc *StreamConsumer) Messages() <-chan *kgo.Record {
	return sc.messages
}
