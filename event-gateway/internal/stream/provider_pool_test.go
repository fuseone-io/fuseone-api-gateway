// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
)

// fakeProvider counts its Close calls.
type fakeProvider struct {
	conn   model.StreamConnection
	closed atomic.Int32
}

func (f *fakeProvider) Type() string { return f.conn.ConnectionType }
func (f *fakeProvider) Publish(context.Context, string, PublishRequest) (*PublishResponse, error) {
	return nil, nil
}
func (f *fakeProvider) FetchOnce(context.Context, string, string, string, int, time.Duration) (*Batch, error) {
	return &Batch{}, nil
}
func (f *fakeProvider) Subscribe(context.Context, string, string, string) (<-chan Message, io.Closer, error) {
	return nil, nil, ErrNotSupported
}

func (f *fakeProvider) SubscribeSession(ctx context.Context, topic, group, offsetReset string) (<-chan Message, io.Closer, error) {
	return f.Subscribe(ctx, topic, group, offsetReset)
}
func (f *fakeProvider) ListGroups(context.Context, string, string) ([]GroupInfo, error) {
	return nil, nil
}
func (f *fakeProvider) DescribeGroup(context.Context, string, string) (*GroupInfo, error) {
	return nil, nil
}
func (f *fakeProvider) ResetGroup(context.Context, string, string, string) error { return nil }
func (f *fakeProvider) Ping(context.Context) error                               { return nil }
func (f *fakeProvider) Close() error                                             { f.closed.Add(1); return nil }

// fakePool opens fake providers, failing while fail is set.
func fakePool(t *testing.T) (*ProviderPool, *[]*fakeProvider, *atomic.Bool) {
	t.Helper()
	var opened []*fakeProvider
	fail := new(atomic.Bool)
	p := NewProviderPool(Settings{}, zap.NewNop())
	p.open = func(conn model.StreamConnection, _ Settings, _ *zap.Logger) (StreamProvider, error) {
		if fail.Load() {
			return nil, errors.New("broker down")
		}
		f := &fakeProvider{conn: conn}
		opened = append(opened, f)
		return f, nil
	}
	t.Cleanup(p.Close)
	return p, &opened, fail
}

func kafkaConn(id uuid.UUID, brokers ...string) model.StreamConnection {
	return model.StreamConnection{ID: id, ConnectionType: "kafka", Brokers: brokers}
}

func TestProviderPoolReusesAnUnchangedConnection(t *testing.T) {
	p, opened, _ := fakePool(t)
	id := uuid.New()
	a, err := p.Acquire(kafkaConn(id, "b1:9092"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.Acquire(kafkaConn(id, "b1:9092"))
	if err != nil {
		t.Fatal(err)
	}
	if a != b || len(*opened) != 1 {
		t.Fatalf("an unchanged connection opened %d providers", len(*opened))
	}
	p.Retain(map[uuid.UUID]bool{id: true})
	if n := (*opened)[0].closed.Load(); n != 0 {
		t.Fatalf("provider in use closed %d times", n)
	}
}

func TestProviderPoolReplacesAnEditedConnection(t *testing.T) {
	p, opened, _ := fakePool(t)
	id := uuid.New()
	pass := "old"
	conn := kafkaConn(id, "b1:9092")
	conn.SASLPassword = &pass
	old, _ := p.Acquire(conn)

	edited := kafkaConn(id, "b1:9092")
	rotated := "new"
	edited.SASLPassword = &rotated
	cur, err := p.Acquire(edited)
	if err != nil {
		t.Fatal(err)
	}
	if cur == old || len(*opened) != 2 {
		t.Fatal("an edited connection kept its provider")
	}
	if (*opened)[0].closed.Load() != 0 {
		t.Fatal("the replaced provider closed before the new snapshot was published")
	}
	p.Retain(map[uuid.UUID]bool{id: true})
	if (*opened)[0].closed.Load() != 1 || (*opened)[1].closed.Load() != 0 {
		t.Fatal("Retain must close the replaced provider, and only it")
	}
	if again, _ := p.Acquire(edited); again != cur {
		t.Fatal("the new provider was not kept")
	}
}

func TestProviderPoolRetiresAConnectionThatNoLongerOpens(t *testing.T) {
	p, opened, fail := fakePool(t)
	id := uuid.New()
	_, _ = p.Acquire(kafkaConn(id, "b1:9092"))

	fail.Store(true)
	if _, err := p.Acquire(kafkaConn(id, "b2:9092")); err == nil {
		t.Fatal("open failure not reported")
	}
	p.Retain(map[uuid.UUID]bool{id: true})
	if (*opened)[0].closed.Load() != 1 {
		t.Fatal("a provider with the old settings kept running")
	}

	fail.Store(false)
	if _, err := p.Acquire(kafkaConn(id, "b2:9092")); err != nil || len(*opened) != 2 {
		t.Fatalf("retry did not open the connection: %v", err)
	}
}

func TestProviderPoolRetainClosesUnusedProviders(t *testing.T) {
	p, opened, _ := fakePool(t)
	keep, drop := uuid.New(), uuid.New()
	_, _ = p.Acquire(kafkaConn(keep, "b1:9092"))
	_, _ = p.Acquire(kafkaConn(drop, "b2:9092"))
	p.Retain(map[uuid.UUID]bool{keep: true})
	if (*opened)[0].closed.Load() != 0 || (*opened)[1].closed.Load() != 1 {
		t.Fatal("Retain must close only the providers no Event API uses")
	}
	p.Close()
	if (*opened)[0].closed.Load() != 1 || (*opened)[1].closed.Load() != 1 {
		t.Fatal("Close must close each live provider once")
	}
}

// A connection whose credentials could not be opened gets no provider, and
// the one opened before with its old credentials closes at the next Retain.
func TestProviderPoolRefusesAConnectionItCannotOpen(t *testing.T) {
	p, opened, _ := fakePool(t)
	id := uuid.New()
	_, _ = p.Acquire(kafkaConn(id, "b1:9092"))

	sealed := kafkaConn(id, "b1:9092")
	sealed.SealErr = errors.New("sasl_password is sealed and GATEWAY_CONFIG_KEY is not set")
	if _, err := p.Acquire(sealed); err == nil || !errors.Is(err, sealed.SealErr) {
		t.Fatalf("Acquire: %v", err)
	}
	if len(*opened) != 1 {
		t.Fatal("a provider was opened without the credentials")
	}
	p.Retain(map[uuid.UUID]bool{id: true})
	if (*opened)[0].closed.Load() != 1 {
		t.Fatal("the provider with the old credentials kept running")
	}
}
