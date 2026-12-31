// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"slices"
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
	"github.com/fuseone/api-gateway/internal/testdb"
)

type registryWithHooks struct {
	*repository.DataPlaneRepository
	*repository.StreamRepository
	onOpen func()
	lookup func(context.Context, []string) ([]string, error)
}

func (r *registryWithHooks) Open(ctx context.Context, id, env uuid.UUID, c repository.Contact, s repository.StreamOpen) error {
	if err := r.StreamRepository.Open(ctx, id, env, c, s); err != nil {
		return err
	}
	if r.onOpen != nil {
		r.onOpen()
	}
	return nil
}

func (r *registryWithHooks) InactiveSerials(ctx context.Context, serials []string) ([]string, error) {
	if r.lookup != nil {
		return r.lookup(ctx, serials)
	}
	return r.DataPlaneRepository.InactiveSerials(ctx, serials)
}

type recordingConfigStream struct {
	pb.ConfigDiscovery_WatchServer
	ctx   context.Context
	sent  []uint64
	first func()
}

func (s *recordingConfigStream) Context() context.Context { return s.ctx }

func (s *recordingConfigStream) Send(snap *pb.ConfigSnapshot) error {
	s.sent = append(s.sent, snap.Revision)
	if len(s.sent) == 1 && s.first != nil {
		s.first()
	}
	if len(s.sent) > 1 {
		return errors.New("stop after unexpected update")
	}
	return nil
}

// Insert revocations at specific points in Watch and RefreshAll, without
// relying on the order in which the listener and stream goroutines run.
func TestARevokedCertificateGetsNoConfiguration(t *testing.T) {
	for _, phase := range []string{"before_refresh", "lookup_error", "after_lookup", "during_open"} {
		t.Run(phase, func(t *testing.T) {
			pool, _ := testdb.Pool(t)
			env := testdb.Env(t, pool, "production")
			dps := repository.NewDataPlaneRepository(pool)
			cfg := repository.NewGatewayConfigRepository(pool)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, err := dps.Register(ctx, env, "edge", "0b", time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			write := func(id string) {
				if _, err := cfg.Put(ctx, env, "routes", id, json.RawMessage(`{"uri":"/test"}`)); err != nil {
					t.Fatal(err)
				}
			}
			revoke := func() {
				serials, err := dps.Revoke(ctx, env, "edge")
				if err != nil || !slices.Equal(serials, []string{"0b"}) {
					t.Fatalf("revoke: %v %v", serials, err)
				}
			}
			write("one")
			streams := repository.NewStreamRepository(pool)
			registry := &registryWithHooks{DataPlaneRepository: dps, StreamRepository: streams}
			hub := NewHub(cfg)
			hub.WatchRevocations(registry)
			presence := NewPresence(streams, "cp-test", "test", zap.NewNop())
			if err := presence.Start(ctx); err != nil {
				t.Fatal(err)
			}
			server := NewServer(hub, registry, registry, presence, zap.NewNop())
			cert := &x509.Certificate{SerialNumber: big.NewInt(11)}
			p := &peer.Peer{Addr: &net.TCPAddr{}, AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}}}
			stream := &recordingConfigStream{ctx: peer.NewContext(ctx, p)}
			want := []uint64{1}
			switch phase {
			case "during_open":
				want = nil
				registry.onOpen = func() {
					revoke()
					hub.RefreshAll(ctx)
				}
			case "after_lookup":
				registry.lookup = func(ctx context.Context, serials []string) ([]string, error) {
					inactive, err := dps.InactiveSerials(ctx, serials)
					if err != nil || len(inactive) != 0 {
						t.Fatalf("initial lookup: %v %v", inactive, err)
					}
					// The listener cannot process notifications until RefreshAll returns.
					revoke()
					write("two")
					return inactive, nil
				}
				stream.first = func() { hub.RefreshAll(ctx) }
			default:
				if phase == "lookup_error" {
					registry.lookup = func(context.Context, []string) ([]string, error) {
						return nil, errors.New("temporary registry error")
					}
				}
				stream.first = func() {
					revoke()
					write("two")
					hub.RefreshAll(ctx)
				}
			}
			err := server.Watch(&pb.WatchRequest{}, stream)
			if !slices.Equal(stream.sent, want) || status.Code(err) != codes.PermissionDenied {
				t.Fatalf("sent revisions %v, want %v and PermissionDenied (Watch returned %v)", stream.sent, want, err)
			}
		})
	}
}
