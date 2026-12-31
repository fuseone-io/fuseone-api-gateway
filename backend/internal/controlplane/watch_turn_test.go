// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
)

// Pause Watch at the first cancellable wait after tracking the stream.
// The in-memory registry does no I/O and never calls Done.
type turnBarrier struct {
	context.Context
	presence *Presence
	waiting  chan *liveStream
	once     sync.Once
}

func (b *turnBarrier) Done() <-chan struct{} {
	b.presence.mu.Lock()
	defer b.presence.mu.Unlock()
	for _, l := range b.presence.streams {
		b.once.Do(func() {
			l.turn <- struct{}{} // stand in for Report
			b.waiting <- l
		})
	}
	return b.Context.Done()
}

func TestReviewWatchRevalidatesAfterWaitingForReport(t *testing.T) {
	for _, mode := range []string{"revoked", "expired"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			cert := &x509.Certificate{SerialNumber: big.NewInt(11)}
			p := &peer.Peer{Addr: &net.TCPAddr{}, AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}}}
			dp := &repository.DataPlane{ID: uuid.New(), EnvironmentID: uuid.New(), CertSerial: "0b"}
			dps := &fakeDataPlanes{dps: map[string]*repository.DataPlane{"0b": dp}}
			presence := NewPresence(&fakeInstances{}, "cp", "test", zap.NewNop())
			if err := presence.Start(ctx); err != nil {
				t.Fatal(err)
			}
			src := &fakeSource{revs: map[uuid.UUID]int64{dp.EnvironmentID: 5}}
			server := NewServer(NewHub(src), dps, dps, presence, zap.NewNop())
			barrier := &turnBarrier{Context: peer.NewContext(ctx, p), presence: presence, waiting: make(chan *liveStream, 1)}
			stream := &recordingConfigStream{ctx: barrier, first: cancel}
			done := make(chan error, 1)
			go func() { done <- server.Watch(&pb.WatchRequest{}, stream) }()
			want := codes.PermissionDenied
			select {
			case l := <-barrier.waiting:
				if mode == "revoked" {
					// Revocation committed, notification still pending.
					dps.mu.Lock()
					revoked := *dp
					now := time.Now()
					revoked.RevokedAt = &now
					dps.dps["0b"] = &revoked
					dps.mu.Unlock()
				} else {
					l.end()
					want = codes.Unavailable
				}
				<-l.turn
			case <-ctx.Done():
				t.Fatal("Watch never waited for its turn")
			}
			if err := <-done; len(stream.sent) != 0 || status.Code(err) != want {
				t.Fatalf("sent %v, error %v, want no snapshot and %v", stream.sent, err, want)
			}
		})
	}
}

func TestReviewUntrackingEndsTheStreamForWaitingReports(t *testing.T) {
	p := NewPresence(&fakeInstances{}, "cp", "test", zap.NewNop())
	l := p.track(uuid.New(), uuid.New(), uuid.New(), uuid.New(), "a:1")
	p.untrack(l.id)
	select {
	case <-l.gone:
	default:
		t.Fatal("a report that already has a reference can still take the turn")
	}
}

// A live stream is visible locally before its first send takes the turn.
func TestReviewFirstReportNeedsARecordedSend(t *testing.T) {
	e := start(t)
	clients, dp := e.sameCert(t, "edge", 1)
	id := uuid.New()
	instance := e.presence.Instance()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := e.dps.Open(ctx, dp, e.envID, repository.Contact{Stream: id.String()}, repository.StreamOpen{ID: id, Instance: instance}); err != nil {
		t.Fatal(err)
	}
	e.presence.track(id, dp, e.envID, instance, "a:1")
	defer e.presence.untrack(id)
	_, err := clients[0].Report(ctx, &pb.ApplyReport{Serving: 5, Stream: id.String()})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("before first send: %v, want retry", err)
	}
	e.locked(func(d *fakeDataPlanes) {
		if len(d.streams[id].reports) != 0 {
			t.Fatal("report recorded before first send")
		}
	})
}
