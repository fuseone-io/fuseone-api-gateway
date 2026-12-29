// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

type ProduceRequest struct {
	Key     *string            `json:"key,omitempty"`
	Value   json.RawMessage    `json:"value"`
	Headers map[string]string  `json:"headers,omitempty"`
}

type ProduceResponse struct {
	Partition int32     `json:"partition"`
	Offset    int64     `json:"offset"`
	Timestamp time.Time `json:"timestamp"` // the record's, to the millisecond
}

// Produce publishes a record with client, which the caller owns.
func Produce(ctx context.Context, client *kgo.Client, topic string, req ProduceRequest) (*ProduceResponse, error) {
	record := &kgo.Record{
		Topic: topic,
		Value: req.Value,
	}

	if req.Key != nil {
		record.Key = []byte(*req.Key)
	}

	for k, v := range req.Headers {
		record.Headers = append(record.Headers, kgo.RecordHeader{Key: k, Value: []byte(v)})
	}

	// Synchronous produce with ack
	results := client.ProduceSync(ctx, record)
	if err := results.FirstErr(); err != nil {
		return nil, fmt.Errorf("produce: %w", err)
	}

	r := results[0].Record
	return &ProduceResponse{
		Partition: r.Partition,
		Offset:    r.Offset,
		Timestamp: r.Timestamp.UTC(),
	}, nil
}
