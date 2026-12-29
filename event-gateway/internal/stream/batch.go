// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"sync"
)

// Batch holds what FetchOnce took, and its consumer, until Close.
type Batch struct {
	Messages []Message

	commit func(context.Context) error
	close  func()
	once   sync.Once
}

// Commit moves the group past the batch's messages. Call it once they
// were delivered, before Close.
func (b *Batch) Commit(ctx context.Context) error {
	if b.commit == nil || len(b.Messages) == 0 {
		return nil
	}
	return b.commit(ctx)
}

// Close releases the consumer. Messages not committed go to the group's
// next reader. Calling it again does nothing.
func (b *Batch) Close() {
	b.once.Do(func() {
		if b.close != nil {
			b.close()
		}
	})
}

// NewBatch is a batch whose Commit calls commit and whose Close calls
// close; either may be nil. For providers outside this package.
func NewBatch(msgs []Message, commit func(context.Context) error, close func()) *Batch {
	return &Batch{Messages: msgs, commit: commit, close: close}
}

// WithAck returns m acknowledged by ack. For providers outside this
// package.
func (m Message) WithAck(ack func()) Message {
	m.ack = ack
	return m
}
