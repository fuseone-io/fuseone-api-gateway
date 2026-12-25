// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
)

type fakeGeoipSource struct {
	mu   sync.Mutex
	meta *repository.GeoipDatabase
	data []byte
}

func (f *fakeGeoipSource) set(edition string, data []byte) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	f.meta = &repository.GeoipDatabase{Edition: edition, Version: "1", SHA256: sha, Size: int64(len(data))}
	f.data = data
	return sha
}

func (f *fakeGeoipSource) Current(context.Context) (*repository.GeoipDatabase, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.meta, nil
}

func (f *fakeGeoipSource) Data(_ context.Context, sha string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.meta == nil || f.meta.SHA256 != sha {
		return nil, nil
	}
	return f.data, nil
}

// receive reads one database off the stream.
func receive(t *testing.T, s pb.ConfigDiscovery_WatchGeoipClient) (*pb.GeoipChunk, []byte) {
	t.Helper()
	var head *pb.GeoipChunk
	var data []byte
	for {
		c, err := s.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if head == nil {
			head = c
		} else if c.Sha256 != "" {
			t.Fatal("a later chunk carries the header")
		}
		data = append(data, c.Data...)
		if c.Last {
			return head, data
		}
	}
}

func TestDataPlanesGetTheGeoipDatabaseInChunksThenEachNewOne(t *testing.T) {
	e := start(t)
	src := &fakeGeoipSource{}
	big := bytes.Repeat([]byte("geo"), geoipChunk) // three chunks
	sha := src.set("GeoLite2-City", big)
	e.geoip.src = src
	if err := e.geoip.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	c, _ := e.dataPlane(t, "edge-1", true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := c.WatchGeoip(ctx, &pb.GeoipRequest{})
	if err != nil {
		t.Fatal(err)
	}
	head, data := receive(t, s)
	if head.Sha256 != sha || head.Edition != "GeoLite2-City" || head.Size != uint64(len(big)) || !bytes.Equal(data, big) {
		t.Fatalf("got %s %s %d, %d bytes", head.Sha256, head.Edition, head.Size, len(data))
	}
	next := src.set("GeoLite2-City", []byte("newer"))
	if err := e.geoip.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if head, data := receive(t, s); head.Sha256 != next || string(data) != "newer" {
		t.Fatalf("next: %s %q", head.Sha256, data)
	}
}

func TestADataPlaneWithTheDatabaseGetsNothingUntilANewOne(t *testing.T) {
	e := start(t)
	src := &fakeGeoipSource{}
	sha := src.set("GeoLite2-Country", []byte("db"))
	e.geoip.src = src
	_ = e.geoip.Refresh(context.Background())
	c, _ := e.dataPlane(t, "edge-1", true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := c.WatchGeoip(ctx, &pb.GeoipRequest{KnownSha256: sha})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	go func() {
		head, _ := receive(t, s)
		got <- head.Sha256
	}()
	select {
	case sha := <-got:
		t.Fatalf("sent the known database %s", sha)
	case <-time.After(200 * time.Millisecond):
	}
	next := src.set("GeoLite2-Country", []byte("db2"))
	_ = e.geoip.Refresh(context.Background())
	if sha := <-got; sha != next {
		t.Fatalf("got %s", sha)
	}
}

func TestAnUnknownDataPlaneGetsNoGeoipDatabase(t *testing.T) {
	e := start(t)
	c, _ := e.dataPlane(t, "stranger", false)
	s, err := c.WatchGeoip(context.Background(), &pb.GeoipRequest{})
	if err == nil {
		_, err = s.Recv()
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("got %v", err)
	}
}

func TestReportsCarryTheGeoipDatabaseInUse(t *testing.T) {
	e := start(t)
	c, _ := e.dataPlane(t, "edge-1", true)
	stream := watch(t, c)
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	_, err := c.Report(context.Background(), &pb.ApplyReport{Serving: 1,
		Geoip: &pb.GeoipDatabase{DatabaseType: "GeoLite2-City", BuildEpoch: 1766400000, Sha256: "ab"}})
	if err != nil {
		t.Fatal(err)
	}
	e.dps.mu.Lock()
	defer e.dps.mu.Unlock()
	got := e.dps.applied[len(e.dps.applied)-1].a.Geoip
	if got != (repository.GeoipInUse{Type: "GeoLite2-City", BuildEpoch: 1766400000, SHA256: "ab"}) {
		t.Fatalf("recorded %+v", got)
	}
}
