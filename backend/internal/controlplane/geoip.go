// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
)

// geoipChunk is how much of a database one message carries.
const geoipChunk = 1 << 20

// GeoipSource is where the database is kept (repository.GeoipRepository).
type GeoipSource interface {
	Current(ctx context.Context) (*repository.GeoipDatabase, error)
	Data(ctx context.Context, sha string) ([]byte, error)
}

type geoipFile struct {
	meta repository.GeoipDatabase
	data []byte
}

// GeoipHub holds the GeoIP database data planes get, read once from the
// store each time it changes, and tells the streams of a new one.
type GeoipHub struct {
	src    GeoipSource
	logger *zap.Logger
	mu     sync.Mutex
	cur    *geoipFile
	// closed, and replaced, when cur changes
	changed chan struct{}
}

func NewGeoipHub(src GeoipSource, logger *zap.Logger) *GeoipHub {
	return &GeoipHub{src: src, logger: logger, changed: make(chan struct{})}
}

// Run reads the store every `every` for a new database.
func (h *GeoipHub) Run(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := h.Refresh(ctx); err != nil && ctx.Err() == nil {
			h.logger.Warn("reading the GeoIP database", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Refresh takes the database in the store if it is another one.
func (h *GeoipHub) Refresh(ctx context.Context) error {
	meta, err := h.src.Current(ctx)
	if err != nil || meta == nil {
		return err
	}
	h.mu.Lock()
	same := h.cur != nil && h.cur.meta.SHA256 == meta.SHA256
	h.mu.Unlock()
	if same {
		return nil
	}
	data, err := h.src.Data(ctx, meta.SHA256)
	if err != nil || data == nil {
		// replaced meanwhile: the next refresh takes the newer one
		return err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != meta.SHA256 {
		return fmt.Errorf("the stored GeoIP database does not match its SHA-256 %s", meta.SHA256)
	}
	h.mu.Lock()
	h.cur = &geoipFile{meta: *meta, data: data}
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
	h.logger.Info("GeoIP database for the data planes", zap.String("edition", meta.Edition),
		zap.String("version", meta.Version), zap.String("sha256", meta.SHA256))
	return nil
}

func (h *GeoipHub) latest() (*geoipFile, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cur, h.changed
}

// WatchGeoip streams the GeoIP database the data plane lacks, then each new one.
func (s *Server) WatchGeoip(req *pb.GeoipRequest, stream pb.ConfigDiscovery_WatchGeoipServer) error {
	ctx := stream.Context()
	dp, _, err := s.dataPlane(ctx)
	if err != nil {
		return err
	}
	if s.Geoip == nil {
		<-ctx.Done()
		return nil
	}
	known := req.KnownSha256
	for first := true; ; first = false {
		f, changed := s.Geoip.latest()
		if f != nil && f.meta.SHA256 != known {
			// a certificate revoked since the stream opened gets no more
			if !first {
				if _, _, err := s.dataPlane(ctx); err != nil {
					return err
				}
			}
			if err := sendGeoip(stream, f); err != nil {
				return err
			}
			known = f.meta.SHA256
			s.logger.Info("GeoIP database sent", zap.String("name", dp.Name), zap.String("sha256", known))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
}

func sendGeoip(stream pb.ConfigDiscovery_WatchGeoipServer, f *geoipFile) error {
	for off := 0; ; off += geoipChunk {
		end := min(off+geoipChunk, len(f.data))
		c := &pb.GeoipChunk{Data: f.data[off:end], Last: end == len(f.data)}
		if off == 0 {
			c.Sha256, c.Edition, c.Size = f.meta.SHA256, f.meta.Edition, uint64(len(f.data))
		}
		if err := stream.Send(c); err != nil {
			return err
		}
		if c.Last {
			return nil
		}
	}
}
