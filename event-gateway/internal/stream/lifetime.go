// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
)

// ErrClosed is returned by a provider's calls after Close.
var ErrClosed = errors.New("stream provider closed")

// lifetime is a provider's: Close ends it, and with it the sessions and
// calls in progress.
type lifetime struct {
	ctx  context.Context
	stop context.CancelFunc
}

func newLifetime() lifetime {
	ctx, stop := context.WithCancel(context.Background())
	return lifetime{ctx: ctx, stop: stop}
}

func (l lifetime) closed() bool { return l.ctx.Err() != nil }

// bind returns a context that ends with ctx or with the provider. The
// caller calls done when finished with it.
func (l lifetime) bind(ctx context.Context) (bound context.Context, done func(), err error) {
	if l.closed() {
		return nil, nil, ErrClosed
	}
	bound, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(l.ctx, cancel)
	return bound, func() { unhook(); cancel() }, nil
}

// fail turns err into ErrClosed when the provider closed meanwhile.
func (l lifetime) fail(err error) error {
	if err != nil && l.closed() {
		return ErrClosed
	}
	return err
}
