// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/controlplane/pki"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

type replica struct {
	addr     string
	hub      *Hub
	presence *Presence
	grpc     *grpc.Server
}

// startReplica starts a control plane on pool, as `control-plane serve`
// does, with its own hub and instance.
func startReplica(t *testing.T, ca *pki.CA, pool *pgxpool.Pool) *replica {
	t.Helper()
	certPEM, keyPEM, err := ca.IssueServer([]string{"127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, _, _ := ca.PEM()
	tlsConf, err := ServerTLS(certPEM, keyPEM, caPEM)
	if err != nil {
		t.Fatal(err)
	}
	streams := repository.NewStreamRepository(pool)
	r := &replica{hub: NewHub(repository.NewGatewayConfigRepository(pool)),
		presence: NewPresence(streams, "cp", "test", zap.NewNop())}
	if err := r.presence.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.grpc = grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsConf)))
	pb.RegisterConfigDiscoveryServer(r.grpc, NewServer(r.hub, repository.NewDataPlaneRepository(pool), streams,
		r.presence, zap.NewNop()))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.addr = lis.Addr().String()
	go func() { _ = r.grpc.Serve(lis) }()
	t.Cleanup(r.grpc.Stop)
	return r
}

func TestTwoReplicasShowTheStreamsOfOneCertificate(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	env := testdb.Env(t, pool, "production")
	cfg := repository.NewGatewayConfigRepository(pool)
	if _, err := cfg.Put(ctx, env, "routes", "r1", json.RawMessage(`{"uri":"/a"}`)); err != nil {
		t.Fatal(err)
	}
	ca, err := pki.NewCA("test CA", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	one, two := startReplica(t, ca, pool), startReplica(t, ca, pool)
	certPEM, keyPEM, serial, err := ca.IssueDataPlane("edge-1", "production", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.NewDataPlaneRepository(pool).Register(ctx, env, "edge-1", serial, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	pair, _ := tls.X509KeyPair(certPEM, keyPEM)
	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	dial := func(r *replica) pb.ConfigDiscoveryClient {
		conn, err := grpc.NewClient(r.addr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{pair}, RootCAs: roots, ServerName: "127.0.0.1"})))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return pb.NewConfigDiscoveryClient(conn)
	}
	streams := repository.NewStreamRepository(pool)
	view := func() *repository.CapabilityView {
		t.Helper()
		v, err := streams.Capabilities(ctx, env)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	follow := func(c pb.ConfigDiscoveryClient) pb.ConfigDiscovery_WatchClient {
		t.Helper()
		wctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		t.Cleanup(cancel)
		s, err := c.Watch(wctx, &pb.WatchRequest{Capabilities: []string{CapabilityServiceBinding}})
		if err != nil {
			t.Fatal(err)
		}
		snap, err := s.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Report(wctx, &pb.ApplyReport{Serving: snap.Revision, Stream: snap.Stream}); err != nil {
			t.Fatal(err)
		}
		return s
	}

	a, b := dial(one), dial(two)
	follow(a)
	watchB := follow(b)
	v := view()
	if v.State != repository.StateOK || len(v.DataPlanes) != 1 || len(v.DataPlanes[0].Streams) != 2 || v.DataPlanes[0].Mixed {
		t.Fatalf("two replicas: %+v", v.DataPlanes)
	}

	// The first replica stops in order: its stream closes, the other holds.
	if err := one.presence.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	one.grpc.Stop()
	if v := view(); v.State != repository.StateOK || len(v.DataPlanes[0].Streams) != 1 {
		t.Fatalf("after an orderly stop: %+v", v.DataPlanes)
	}

	// The second one is lost to the registry past the TTL (a crash, or the
	// database away): unknown, whatever its stream still does.
	if _, err := pool.Exec(ctx, `UPDATE control_plane_instances SET seen_at = NOW() - interval '91 seconds'`); err != nil {
		t.Fatal(err)
	}
	if v := view(); v.State != repository.StateUnknown || v.Reasons[repository.ReasonNoLiveStream] != 1 {
		t.Fatalf("instance expired: %+v", v)
	}
	// Back, it renews itself as a new instance and ends what it no longer
	// vouches for: the data plane comes back and confirms again.
	two.presence.Every = 20 * time.Millisecond
	rctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go two.presence.Run(rctx)
	if _, err := watchB.Recv(); status.Code(err) != codes.Unavailable {
		t.Fatalf("want the stream ended, got %v", err)
	}
	follow(b)
	if v := view(); v.State != repository.StateOK || len(v.DataPlanes[0].Streams) != 1 {
		t.Fatalf("back: %+v", v.DataPlanes)
	}
}
