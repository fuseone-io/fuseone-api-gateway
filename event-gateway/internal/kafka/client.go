// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"fmt"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/fuseone/event-gateway/internal/model"
)

// NewClient builds a client for the connection, with its security
// settings and opts. The caller owns it and closes it.
func NewClient(conn model.KafkaConnection, opts ...kgo.Opt) (*kgo.Client, error) {
	security, err := SecurityOpts(conn)
	if err != nil {
		return nil, err
	}
	all := append([]kgo.Opt{kgo.SeedBrokers(conn.Brokers...)}, opts...)
	client, err := kgo.NewClient(append(all, security...)...)
	if err != nil {
		return nil, fmt.Errorf("create kafka client: %w", err)
	}
	return client, nil
}
