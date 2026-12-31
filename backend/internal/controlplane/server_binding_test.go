// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
)

// boundConfig: an environment with an ordinary application and a
// subscription's consumer bound to svc-a, whose key names the revision.
func boundConfig(env string, rev int64) string {
	return fmt.Sprintf(`{"routes":[{"id":"r-%[1]s","service_id":"svc-a"}],"consumers":[`+
		`{"username":"app-%[1]s","plugins":{"key-auth":{"key":"k-app-%[1]s"}}},`+
		`{"username":"dev-%[1]s","labels":{"_fuseone_service":"svc-a","_fuseone_subscription":"s"},"plugins":{"key-auth":{"key":"fo_%[1]s_%[2]d"}}}]}`,
		env, rev)
}

func watchAs(t *testing.T, c pb.ConfigDiscoveryClient, known uint64, caps ...string) pb.ConfigDiscovery_WatchClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	stream, err := c.Watch(ctx, &pb.WatchRequest{KnownRevision: known, Version: "test", Hostname: "h", Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

func recvConfig(t *testing.T, s pb.ConfigDiscovery_WatchClient) *pb.ConfigSnapshot {
	t.Helper()
	got, err := s.Recv()
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// holdsKey tells whether a snapshot sent carries the bound key of env at rev.
func holdsKey(snap *pb.ConfigSnapshot, env string, rev int64) bool {
	return strings.Contains(string(snap.Config), fmt.Sprintf(`"fo_%s_%d"`, env, rev))
}

// dataPlaneIn registers a data plane of another environment.
func (e *env) dataPlaneIn(t *testing.T, name string, envID uuid.UUID, slug string) pb.ConfigDiscoveryClient {
	t.Helper()
	certPEM, keyPEM, serial, err := e.ca.IssueDataPlane(name, slug, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e.dps.mu.Lock()
	e.dps.dps[serial] = &repository.DataPlane{ID: uuid.New(), EnvironmentID: envID,
		EnvironmentSlug: slug, Name: name, CertSerial: serial}
	e.dps.mu.Unlock()
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return e.client(t, &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: e.caPool, ServerName: "127.0.0.1"})
}

// A data plane gets the bound consumers only when its stream tells, by
// the exact name, that it enforces the binding: on the first snapshot, on
// a reconnection that knows the revision already, and on each update.
// Neither the version nor a near name stands for it.
func TestOnlyStreamsThatEnforceTheBindingGetBoundConsumers(t *testing.T) {
	e := start(t)
	e.src.body = func(_ uuid.UUID, rev int64) string { return boundConfig("prod", rev) }
	e.src.set(e.envID, 3)
	c, _ := e.dataPlane(t, "edge-1", true)

	without := [][]string{
		nil,
		{"Consumer-Service-Binding", "consumer-service-binding ", "consumer-service-binding-v2", "service-binding"},
	}
	for _, caps := range without {
		for _, known := range []uint64{0, 3} {
			snap := recvConfig(t, watchAs(t, c, known, caps...))
			if snap.Revision != 3 || holdsKey(snap, "prod", 3) || !strings.Contains(string(snap.Config), `"k-app-prod"`) {
				t.Fatalf("caps %q known %d: %s", caps, known, snap.Config)
			}
		}
	}
	legacy := watchAs(t, c, 3)
	enforcing := watchAs(t, c, 3, "something-else", CapabilityServiceBinding)
	if snap := recvConfig(t, legacy); holdsKey(snap, "prod", 3) {
		t.Fatalf("legacy first: %s", snap.Config)
	}
	if snap := recvConfig(t, enforcing); snap.Revision != 3 || string(snap.Config) != boundConfig("prod", 3) {
		t.Fatalf("enforcing first: %s", snap.Config)
	}
	e.src.set(e.envID, 4)
	_ = e.hub.Changed(context.Background(), e.envID)
	if snap := recvConfig(t, legacy); snap.Revision != 4 || holdsKey(snap, "prod", 4) || holdsKey(snap, "prod", 3) {
		t.Fatalf("legacy update: %s", snap.Config)
	}
	if snap := recvConfig(t, enforcing); snap.Revision != 4 || string(snap.Config) != boundConfig("prod", 4) {
		t.Fatalf("enforcing update: %s", snap.Config)
	}
}

// Two streams of one certificate, in either order, each get the form their
// own request asks for, then and on each update; nothing passes between
// environments at the same revision.
func TestStreamsOfOneCertificateGetTheirOwnForm(t *testing.T) {
	e := start(t)
	other := uuid.New()
	e.src.body = func(env uuid.UUID, rev int64) string {
		if env == other {
			return boundConfig("staging", rev)
		}
		return boundConfig("prod", rev)
	}
	e.src.set(e.envID, 5)
	e.src.set(other, 5)
	c, _ := e.dataPlane(t, "edge-shared", true)
	staging := e.dataPlaneIn(t, "edge-staging", other, "staging")

	rev := int64(5)
	for _, enforcingFirst := range []bool{true, false} {
		var legacy, enforcing pb.ConfigDiscovery_WatchClient
		if enforcingFirst {
			enforcing = watchAs(t, c, 0, CapabilityServiceBinding)
			legacy = watchAs(t, c, 0)
		} else {
			legacy = watchAs(t, c, 0)
			enforcing = watchAs(t, c, 0, CapabilityServiceBinding)
		}
		stagingLegacy := watchAs(t, staging, 0)
		stagingEnforcing := watchAs(t, staging, 0, CapabilityServiceBinding)
		for round := 0; round < 2; round++ {
			if round == 1 {
				rev++
				e.src.set(e.envID, rev)
				e.src.set(other, rev)
				_ = e.hub.Changed(context.Background(), e.envID)
				_ = e.hub.Changed(context.Background(), other)
			}
			if snap := recvConfig(t, enforcing); snap.Revision != uint64(rev) || string(snap.Config) != boundConfig("prod", rev) {
				t.Fatalf("enforcing (first %v, round %d): %d %s", enforcingFirst, round, snap.Revision, snap.Config)
			}
			if snap := recvConfig(t, legacy); snap.Revision != uint64(rev) || holdsKey(snap, "prod", rev) || strings.Contains(string(snap.Config), "staging") {
				t.Fatalf("legacy (first %v, round %d): %s", enforcingFirst, round, snap.Config)
			}
			if snap := recvConfig(t, stagingEnforcing); string(snap.Config) != boundConfig("staging", rev) {
				t.Fatalf("staging enforcing: %s", snap.Config)
			}
			if snap := recvConfig(t, stagingLegacy); holdsKey(snap, "staging", rev) || strings.Contains(string(snap.Config), "prod") {
				t.Fatalf("staging legacy: %s", snap.Config)
			}
		}
	}
}

// A configuration the filter cannot read reaches no data plane, with or
// without the capability: the stream ends without a snapshot. A readable
// revision afterwards is sent again.
func TestAConfigurationThatCannotBeFilteredIsNotSent(t *testing.T) {
	e := start(t)
	broken := true
	e.src.body = func(_ uuid.UUID, rev int64) string {
		if broken {
			return `{"consumers":[{"username":"dev-1","labels":"_fuseone_service","plugins":{"key-auth":{"key":"fo_broken"}}}]}`
		}
		return boundConfig("prod", rev)
	}
	e.src.set(e.envID, 8)
	c, _ := e.dataPlane(t, "edge-1", true)
	for _, caps := range [][]string{nil, {CapabilityServiceBinding}} {
		got, err := watchAs(t, c, 0, caps...).Recv()
		if err == nil || status.Code(err) == codes.OK {
			t.Fatalf("caps %q: sent %s", caps, got.GetConfig())
		}
	}
	e.dps.mu.Lock()
	for _, seen := range e.dps.seen {
		if seen.Revision == 8 {
			e.dps.mu.Unlock()
			t.Fatalf("revision 8 recorded as sent: %+v", seen)
		}
	}
	e.dps.mu.Unlock()

	e.src.mu.Lock()
	broken = false
	e.src.mu.Unlock()
	e.src.set(e.envID, 9)
	_ = e.hub.Changed(context.Background(), e.envID)
	if snap := recvConfig(t, watchAs(t, c, 0)); snap.Revision != 9 || holdsKey(snap, "prod", 9) {
		t.Fatalf("after the fix: %d %s", snap.Revision, snap.Config)
	}
}

// The certificate is checked once more right before each send: a data
// plane revoked while its update was prepared gets nothing of it.
func TestARevokedDataPlaneGetsNoPreparedUpdate(t *testing.T) {
	e := start(t)
	e.src.body = func(_ uuid.UUID, rev int64) string { return boundConfig("prod", rev) }
	e.src.set(e.envID, 1)
	c, serial := e.dataPlane(t, "edge-1", true)
	for _, caps := range [][]string{nil, {CapabilityServiceBinding}} {
		stream := watchAs(t, c, 0, caps...)
		recvConfig(t, stream)
		now := time.Now()
		e.dps.mu.Lock()
		e.dps.dps[serial].RevokedAt = &now
		e.dps.mu.Unlock()
		e.src.set(e.envID, e.src.revs[e.envID]+1)
		_ = e.hub.Changed(context.Background(), e.envID)
		if got, err := stream.Recv(); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("caps %q after revocation: %v %v", caps, got.GetRevision(), err)
		}
		e.dps.mu.Lock()
		e.dps.dps[serial].RevokedAt = nil
		e.dps.mu.Unlock()
	}
}
