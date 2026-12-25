// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

// GeoipEditions are the MaxMind databases the gateway reads.
var GeoipEditions = []string{"GeoLite2-City", "GeoLite2-Country", "GeoIP2-City", "GeoIP2-Country"}

// MaxMindDownloads is where MaxMind serves its databases.
const MaxMindDownloads = "https://download.maxmind.com/geoip/databases"

// geoipMaxArchive is the largest archive or database taken: 512 MiB.
const geoipMaxArchive = 512 << 20

// mmdbMarker starts a MaxMind DB's metadata, near the file's end.
var mmdbMarker = []byte("\xab\xcd\xefMaxMind.com")

var hexSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// GeoipStore keeps the settings and the database (repository.GeoipRepository).
type GeoipStore interface {
	Claim(ctx context.Context, force bool) (*repository.GeoipSettings, error)
	RecordCheck(ctx context.Context, s repository.GeoipSettings, failure string) error
	Current(ctx context.Context) (*repository.GeoipDatabase, error)
	Store(ctx context.Context, s repository.GeoipSettings, d repository.GeoipDatabase, data []byte) (bool, error)
}

// GeoipUpdater downloads the GeoIP database from MaxMind when it has a
// newer one, checks it, and keeps it for the control plane to stream.
type GeoipUpdater struct {
	store  GeoipStore
	sealer *sealing.Sealer
	logger *zap.Logger
	client *http.Client
	// BaseURL is MaxMind's download service (MaxMindDownloads).
	BaseURL string
}

func NewGeoipUpdater(store GeoipStore, sealer *sealing.Sealer, logger *zap.Logger) *GeoipUpdater {
	return &GeoipUpdater{store: store, sealer: sealer, logger: logger,
		client: &http.Client{Timeout: 10 * time.Minute}, BaseURL: MaxMindDownloads}
}

// Run checks every `every` (each replica tries; one claims each interval).
func (u *GeoipUpdater) Run(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if changed, err := u.Check(ctx, false); err != nil {
			u.logger.Warn("GeoIP database not updated", zap.Error(err))
		} else if changed {
			u.logger.Info("GeoIP database updated")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Check downloads the database if its turn has come (or force) and MaxMind
// has another one than the one kept. It reports whether it changed; a
// failure is recorded and leaves the database in use.
func (u *GeoipUpdater) Check(ctx context.Context, force bool) (bool, error) {
	claimed, err := u.store.Claim(ctx, force)
	if err != nil || claimed == nil {
		return false, err
	}
	changed, err := u.check(ctx, *claimed)
	why := ""
	if err != nil {
		why = err.Error()
	}
	if rerr := u.store.RecordCheck(ctx, *claimed, why); rerr != nil && err == nil {
		err = rerr
	}
	return changed, err
}

func (u *GeoipUpdater) check(ctx context.Context, s repository.GeoipSettings) (bool, error) {
	if s.AccountID == "" || s.LicenseKey == "" {
		return false, errors.New("no MaxMind account ID or license key")
	}
	if u.sealer == nil {
		return false, errors.New("no GATEWAY_CONFIG_KEY to open the license key with")
	}
	key, err := u.sealer.Open(s.LicenseKey)
	if err != nil {
		return false, errors.New("the license key cannot be opened with this GATEWAY_CONFIG_KEY")
	}
	get := func(suffix string, limit int64) ([]byte, error) {
		q := url.Values{"suffix": {suffix}}
		target := fmt.Sprintf("%s/%s/download?%s", strings.TrimRight(u.BaseURL, "/"), url.PathEscape(s.Edition), q.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		req.SetBasicAuth(s.AccountID, key)
		resp, err := u.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("MaxMind: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			return nil, fmt.Errorf("MaxMind answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return nil, fmt.Errorf("MaxMind: %w", err)
		}
		if int64(len(body)) > limit {
			return nil, fmt.Errorf("MaxMind sent more than %d bytes", limit)
		}
		return body, nil
	}
	sumLine, err := get("tar.gz.sha256", 4096)
	if err != nil {
		return false, err
	}
	fields := strings.Fields(string(sumLine))
	if len(fields) != 2 || !hexSHA256.MatchString(fields[0]) {
		return false, fmt.Errorf("MaxMind's checksum is not \"<sha256> <file>\": %.80q", sumLine)
	}
	archiveSum, archiveName := fields[0], fields[1]
	version := releaseOf(archiveName)
	if cur, err := u.store.Current(ctx); err != nil {
		return false, err
	} else if cur != nil && cur.Edition == s.Edition && (cur.Version == version || (len(cur.Version) == 8 && len(version) == 8 && cur.Version > version)) && version != "" {
		return false, nil
	}
	archive, err := get("tar.gz", geoipMaxArchive)
	if err != nil {
		return false, err
	}
	if got := sha256.Sum256(archive); hex.EncodeToString(got[:]) != archiveSum {
		return false, errors.New("the archive downloaded does not match MaxMind's checksum")
	}
	data, err := mmdbFrom(archive)
	if err != nil {
		return false, err
	}
	sum := sha256.Sum256(data)
	d := repository.GeoipDatabase{Edition: s.Edition, Version: version, SHA256: hex.EncodeToString(sum[:])}
	if cur, _ := u.store.Current(ctx); cur != nil && cur.SHA256 == d.SHA256 {
		return false, nil
	}
	return u.store.Store(ctx, s, d, data)
}

// releaseOf is the release in an archive name: 20261222 of
// GeoLite2-City_20261222.tar.gz.
func releaseOf(name string) string {
	name = strings.TrimSuffix(path.Base(name), ".tar.gz")
	if i := strings.LastIndexByte(name, '_'); i >= 0 {
		return name[i+1:]
	}
	return ""
}

// mmdbFrom is the MaxMind DB in a MaxMind archive.
func mmdbFrom(archive []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("the archive is not gzip: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("no .mmdb file in the archive")
		}
		if err != nil {
			return nil, fmt.Errorf("reading the archive: %w", err)
		}
		if h.Typeflag != tar.TypeReg || !strings.HasSuffix(h.Name, ".mmdb") {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, geoipMaxArchive+1))
		if err != nil {
			return nil, fmt.Errorf("reading the archive: %w", err)
		}
		if len(data) > geoipMaxArchive {
			return nil, errors.New("the database is too large")
		}
		// the metadata is in the last 128 KiB (MaxMind DB format)
		tail := data[max(0, len(data)-128<<10):]
		if !bytes.Contains(tail, mmdbMarker) {
			return nil, fmt.Errorf("%s is not a MaxMind DB", path.Base(h.Name))
		}
		return data, nil
	}
}
