// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/controlplane/pki"
	"github.com/fuseone/api-gateway/internal/repository"
)

// fakeDataPlanes knows data planes by serial and records contacts.
type fakeDataPlanes struct {
	mu      sync.Mutex
	dps     map[string]*repository.DataPlane
	seen    []repository.Contact
	opened  []repository.Contact
	applied []applied
	// The connection of each data plane's current stream.
	stream map[uuid.UUID]string
	// Opened fails this many times.
	failOpened int
	health     map[uuid.UUID][]repository.HealthChecker
}

func (f *fakeDataPlanes) RecordHealth(_ context.Context, id uuid.UUID, checkers []repository.HealthChecker) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.health == nil {
		f.health = map[uuid.UUID][]repository.HealthChecker{}
	}
	f.health[id] = checkers
	return nil
}

type applied struct {
	id uuid.UUID
	a  repository.Applied
}

func (f *fakeDataPlanes) Opened(_ context.Context, id uuid.UUID, c repository.Contact) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failOpened > 0 {
		f.failOpened--
		return errors.New("registry down")
	}
	f.opened = append(f.opened, c)
	if f.stream == nil {
		f.stream = map[uuid.UUID]string{}
	}
	f.stream[id] = c.Addr
	return nil
}

func (f *fakeDataPlanes) Applied(_ context.Context, id uuid.UUID, addr string, a repository.Applied) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stream[id] != addr {
		return false, nil
	}
	f.applied = append(f.applied, applied{id, a})
	return true, nil
}

func (f *fakeDataPlanes) BySerial(_ context.Context, serial string) (*repository.DataPlane, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dps[serial], nil
}

func (f *fakeDataPlanes) Seen(_ context.Context, _ uuid.UUID, c repository.Contact) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, c)
	return nil
}

type env struct {
	ca     *pki.CA
	addr   string
	hub    *Hub
	src    *fakeSource
	dps    *fakeDataPlanes
	envID  uuid.UUID
	caPool *x509.CertPool
	geoip  *GeoipHub
}

func start(t *testing.T) *env { return startWith(t, 0) }

// startWith starts a server that records a live stream's contact every
// `heartbeat` (0: the default).
func startWith(t *testing.T, heartbeat time.Duration) *env {
	t.Helper()
	ca, err := pki.NewCA("test CA", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, err := ca.IssueServer([]string{"127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, _, _ := ca.PEM()
	tlsConf, err := ServerTLS(certPEM, keyPEM, caPEM)
	if err != nil {
		t.Fatal(err)
	}
	src := &fakeSource{revs: map[uuid.UUID]int64{}}
	e := &env{ca: ca, src: src, hub: NewHub(src), envID: uuid.New(),
		dps: &fakeDataPlanes{dps: map[string]*repository.DataPlane{}}, caPool: x509.NewCertPool()}
	e.caPool.AddCert(ca.Cert)
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsConf)))
	server := NewServer(e.hub, e.dps, zap.NewNop())
	e.geoip = NewGeoipHub(&fakeGeoipSource{}, zap.NewNop())
	server.Geoip = e.geoip
	if heartbeat > 0 {
		server.Heartbeat = heartbeat
	}
	pb.RegisterConfigDiscoveryServer(srv, server)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.addr = lis.Addr().String()
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return e
}

// dataPlane issues a certificate, registers it unless `unknown`, and returns
// a client using it.
func (e *env) dataPlane(t *testing.T, name string, register bool) (pb.ConfigDiscoveryClient, string) {
	t.Helper()
	certPEM, keyPEM, serial, err := e.ca.IssueDataPlane(name, "production", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if register {
		e.dps.mu.Lock()
		e.dps.dps[serial] = &repository.DataPlane{ID: uuid.New(), EnvironmentID: e.envID,
			EnvironmentSlug: "production", Name: name, CertSerial: serial}
		e.dps.mu.Unlock()
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return e.client(t, &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: e.caPool,
		ServerName: "127.0.0.1"}), serial
}

func (e *env) client(t *testing.T, conf *tls.Config) pb.ConfigDiscoveryClient {
	t.Helper()
	conn, err := grpc.NewClient(e.addr, grpc.WithTransportCredentials(credentials.NewTLS(conf)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return pb.NewConfigDiscoveryClient(conn)
}

func watch(t *testing.T, c pb.ConfigDiscoveryClient) pb.ConfigDiscovery_WatchClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	stream, err := c.Watch(ctx, &pb.WatchRequest{Version: "test", Hostname: "h", StreamPorts: "9100-9199"})
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

// firstErr opens a stream and returns the error of opening it or of its
// first message: a refused handshake can surface at either.
func firstErr(c pb.ConfigDiscoveryClient) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := c.Watch(ctx, &pb.WatchRequest{})
	if err != nil {
		return err
	}
	_, err = stream.Recv()
	return err
}

func TestADataPlaneGetsItsEnvironmentThenEachNewRevision(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	stream := watch(t, c)

	first, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if first.Revision != 4 || first.Environment != "production" || string(first.Config) != `{"rev":4}` {
		t.Fatalf("first: %v", first)
	}
	e.src.set(e.envID, 5)
	_ = e.hub.Changed(context.Background(), e.envID)
	second, err := stream.Recv()
	if err != nil || second.Revision != 5 {
		t.Fatalf("second: %v %v", second, err)
	}
	e.dps.mu.Lock()
	defer e.dps.mu.Unlock()
	if len(e.dps.seen) < 2 || e.dps.seen[len(e.dps.seen)-1].Revision != 5 {
		t.Fatalf("contacts recorded: %v", e.dps.seen)
	}
}

func TestUnknownAndRevokedDataPlanesAreRefused(t *testing.T) {
	e := start(t)
	unknown, _ := e.dataPlane(t, "stranger", false)
	if err := firstErr(unknown); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unknown certificate: %v", err)
	}

	revoked, serial := e.dataPlane(t, "old", true)
	now := time.Now()
	e.dps.mu.Lock()
	e.dps.dps[serial].RevokedAt = &now
	e.dps.mu.Unlock()
	if err := firstErr(revoked); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("revoked certificate: %v", err)
	}
}

func TestRevokingEndsAnOpenStream(t *testing.T) {
	e := start(t)
	c, serial := e.dataPlane(t, "edge-1", true)
	stream := watch(t, c)
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	e.hub.Kick([]string{serial})
	if _, err := stream.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("after revocation: %v", err)
	}
}

func TestOnlyCertificatesOfTheControlPlaneCAGetIn(t *testing.T) {
	e := start(t)
	// No client certificate.
	noCert := e.client(t, &tls.Config{RootCAs: e.caPool, ServerName: "127.0.0.1"})
	if err := firstErr(noCert); err == nil {
		t.Fatal("accepted without a client certificate")
	}
	// A certificate from another CA.
	other, _ := pki.NewCA("other", time.Hour)
	certPEM, keyPEM, _, _ := other.IssueDataPlane("edge-1", "production", time.Hour)
	pair, _ := tls.X509KeyPair(certPEM, keyPEM)
	foreign := e.client(t, &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: e.caPool,
		ServerName: "127.0.0.1"})
	if err := firstErr(foreign); err == nil {
		t.Fatal("accepted a certificate from another CA")
	}
}

func TestServerTLSIsTLS13PreferringHybridPostQuantum(t *testing.T) {
	ca, _ := pki.NewCA("t", time.Hour)
	certPEM, keyPEM, _ := ca.IssueServer([]string{"x"}, time.Hour)
	caPEM, _, _ := ca.PEM()
	conf, err := ServerTLS(certPEM, keyPEM, caPEM)
	if err != nil {
		t.Fatal(err)
	}
	if conf.MinVersion != tls.VersionTLS13 || conf.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatalf("min version %x, client auth %v", conf.MinVersion, conf.ClientAuth)
	}
	if len(conf.CurvePreferences) == 0 || conf.CurvePreferences[0] != tls.X25519MLKEM768 {
		t.Fatalf("curves %v: X25519MLKEM768 must come first", conf.CurvePreferences)
	}
}

func TestALiveStreamIsRecordedAsSeen(t *testing.T) {
	e := startWith(t, 20*time.Millisecond)
	e.src.set(e.envID, 7)
	c, _ := e.dataPlane(t, "edge-1", true)
	stream := watch(t, c)
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		e.dps.mu.Lock()
		n := len(e.dps.seen)
		e.dps.mu.Unlock()
		if n >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("contacts while idle: %d", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.dps.mu.Lock()
	defer e.dps.mu.Unlock()
	for _, c := range e.dps.seen {
		// the ports it may open for stream routes, for the console
		if c.Revision != 7 || c.Version != "test" || c.Hostname != "h" || c.StreamPorts != "9100-9199" {
			t.Fatalf("seen %+v", e.dps.seen)
		}
	}
}

// A data plane tells what it serves after each snapshot: the revision it
// applied, or one it refused and why. It is recorded for that data plane.
func TestADataPlaneReportsWhatItServes(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, serial := e.dataPlane(t, "edge-1", true)
	if _, err := watch(t, c).Recv(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Report(ctx, &pb.ApplyReport{Serving: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Report(ctx, &pb.ApplyReport{Serving: 4, Refused: 5, Error: "route r1: bad uri"}); err != nil {
		t.Fatal(err)
	}
	// served with errors: the first 50 lines are kept, each cut
	many := []string{"route r2: script: timeout_ms must be at least 1", strings.Repeat("x", 3000)}
	for i := range 60 {
		many = append(many, fmt.Sprintf("route r%d: broken", i))
	}
	if _, err := c.Report(ctx, &pb.ApplyReport{Serving: 6, Errors: many}); err != nil {
		t.Fatal(err)
	}
	e.dps.mu.Lock()
	defer e.dps.mu.Unlock()
	id := e.dps.dps[serial].ID
	kept := append([]string{many[0], strings.Repeat("x", maxApplyError) + "…"}, many[2:50]...)
	want := []applied{
		{id, repository.Applied{Serving: 4, Errors: []string{}}},
		{id, repository.Applied{Serving: 4, Refused: 5, Error: "route r1: bad uri", Errors: []string{}}},
		{id, repository.Applied{Serving: 6, Errors: kept}},
	}
	if !reflect.DeepEqual(e.dps.applied, want) {
		t.Fatalf("recorded %+v, want %+v", e.dps.applied, want)
	}
}

// Only a known, unrevoked data plane reports.
func TestUnknownDataPlanesCannotReport(t *testing.T) {
	e := start(t)
	c, _ := e.dataPlane(t, "edge-9", false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.Report(ctx, &pb.ApplyReport{Serving: 1})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("want PermissionDenied, got %v", err)
	}
	e.dps.mu.Lock()
	defer e.dps.mu.Unlock()
	if len(e.dps.applied) != 0 {
		t.Fatalf("recorded %+v", e.dps.applied)
	}
}

// An error longer than the console shows is cut, not refused.
func TestALongApplyErrorIsCut(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 1)
	c, _ := e.dataPlane(t, "edge-1", true)
	if _, err := watch(t, c).Recv(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	long := strings.Repeat("x", 10_000)
	if _, err := c.Report(ctx, &pb.ApplyReport{Serving: 1, Refused: 2, Error: long}); err != nil {
		t.Fatal(err)
	}
	e.dps.mu.Lock()
	defer e.dps.mu.Unlock()
	if got := len(e.dps.applied[0].a.Error); got > maxApplyError+len("…") {
		t.Fatalf("error kept at %d bytes", got)
	}
}

// A stream starts unconfirmed, and only its own connection's reports
// count: another connection with the same certificate (a previous process,
// late) is not taken.
func TestReportsCountOnlyFromTheCurrentStream(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	certPEM, keyPEM, serial, err := e.ca.IssueDataPlane("edge-1", "production", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e.dps.mu.Lock()
	e.dps.dps[serial] = &repository.DataPlane{ID: uuid.New(), EnvironmentID: e.envID,
		EnvironmentSlug: "production", Name: "edge-1", CertSerial: serial}
	e.dps.mu.Unlock()
	pair, _ := tls.X509KeyPair(certPEM, keyPEM)
	conf := func() *tls.Config {
		return &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: e.caPool, ServerName: "127.0.0.1"}
	}
	old, current := e.client(t, conf()), e.client(t, conf())
	if _, err := watch(t, current).Recv(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := old.Report(ctx, &pb.ApplyReport{Serving: 3, Refused: 4, Error: "late"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("late report: want FailedPrecondition, got %v", err)
	}
	if _, err := current.Report(ctx, &pb.ApplyReport{Serving: 4}); err != nil {
		t.Fatal(err)
	}
	e.dps.mu.Lock()
	defer e.dps.mu.Unlock()
	if len(e.dps.opened) != 1 {
		t.Fatalf("streams opened: %v", e.dps.opened)
	}
	if len(e.dps.applied) != 1 || !reflect.DeepEqual(e.dps.applied[0].a, repository.Applied{Serving: 4, Errors: []string{}}) {
		t.Fatalf("recorded %+v", e.dps.applied)
	}
}

// Until the stream is recorded, nothing is sent: the data plane goes on
// with what it serves and comes back, rather than reporting into a
// registry that still holds the previous stream.
func TestNoSnapshotUntilTheStreamIsRecorded(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	e.dps.mu.Lock()
	e.dps.failOpened = 1
	e.dps.mu.Unlock()
	c, _ := e.dataPlane(t, "edge-1", true)
	if err := firstErr(c); status.Code(err) != codes.Unavailable {
		t.Fatalf("first stream: want Unavailable, got %v", err)
	}
	e.dps.mu.Lock()
	if len(e.dps.seen) != 0 {
		t.Fatalf("contact recorded without a stream: %v", e.dps.seen)
	}
	e.dps.mu.Unlock()
	first, err := watch(t, c).Recv()
	if err != nil || first.Revision != 4 {
		t.Fatalf("again: %v %v", first, err)
	}
}

// A report from a connection that is not the current stream's is refused,
// not acknowledged: the data plane does not take it as told.
func TestAReportNotTakenIsNotAcknowledged(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.Report(ctx, &pb.ApplyReport{Serving: 4})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("report without a stream: want FailedPrecondition, got %v", err)
	}
}

// A data plane's health report replaces its last one, from any of its
// connections; what does not fit is cut, and an unknown status reads as
// unhealthy.
func TestADataPlaneReportsTheHealthOfItsUpstreams(t *testing.T) {
	e := start(t)
	c, serial := e.dataPlane(t, "edge-1", true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	nodes := []*pb.HealthNode{{Host: "10.0.0.1", Port: 80, Status: "healthy", Success: 2},
		{Host: strings.Repeat("h", 400), Port: 70000, Status: "on fire", TcpFailure: 1}}
	report := &pb.HealthReport{Checkers: []*pb.HealthChecker{{Owner: "upstreams/u1", Type: "http", Nodes: nodes}}}
	for i := range maxHealthCheckers + 3 {
		report.Checkers = append(report.Checkers, &pb.HealthChecker{Owner: fmt.Sprintf("routes/r%d", i), Type: "tcp"})
	}
	if _, err := c.ReportHealth(ctx, report); err != nil {
		t.Fatal(err)
	}
	e.dps.mu.Lock()
	got := e.dps.health[e.dps.dps[serial].ID]
	e.dps.mu.Unlock()
	if len(got) != maxHealthCheckers {
		t.Fatalf("%d checkers kept", len(got))
	}
	want := repository.HealthChecker{Owner: "upstreams/u1", Type: "http", Nodes: []repository.HealthNode{
		{Host: "10.0.0.1", Port: 80, Status: "healthy", Success: 2},
		{Host: strings.Repeat("h", maxHealthField), Port: 65535, Status: "unhealthy", TCPFailure: 1}}}
	if !reflect.DeepEqual(got[0], want) {
		t.Fatalf("got %+v", got[0])
	}
	unknown, _ := e.dataPlane(t, "edge-9", false)
	if _, err := unknown.ReportHealth(ctx, &pb.HealthReport{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unknown data plane: %v", err)
	}
}
