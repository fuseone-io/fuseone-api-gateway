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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

type memGeoip struct {
	mu       sync.Mutex
	settings repository.GeoipSettings
	current  *repository.GeoipDatabase
	data     []byte
	checked  []string
	stores   int
}

func (m *memGeoip) Settings(context.Context) (repository.GeoipSettings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings, nil
}
func (m *memGeoip) Claim(ctx context.Context, _ bool) (*repository.GeoipSettings, error) {
	s, _ := m.Settings(ctx)
	if !s.Enabled {
		return nil, nil
	}
	return &s, nil
}
func (m *memGeoip) RecordCheck(_ context.Context, _ repository.GeoipSettings, failure string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checked = append(m.checked, failure)
	return nil
}
func (m *memGeoip) Current(context.Context) (*repository.GeoipDatabase, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.current, nil
}
func (m *memGeoip) Store(_ context.Context, s repository.GeoipSettings, d repository.GeoipDatabase, data []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.Edition != m.settings.Edition {
		return false, nil
	}
	d.Size = int64(len(data))
	m.current, m.data = &d, data
	m.stores++
	return true, nil
}

// fakeMMDB is enough of a MaxMind DB for the updater: its metadata marker.
func fakeMMDB(body string) []byte {
	return append([]byte(body), []byte("\xab\xcd\xefMaxMind.com\xe0")...)
}

func tarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

type fakeMaxMind struct {
	archive   []byte
	sha       string // what .sha256 answers; the archive's by default
	downloads int
	user      string
	pass      string
}

func (f *fakeMaxMind) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user, pass, _ := r.BasicAuth()
	if user != f.user || pass != f.pass {
		http.Error(w, "Invalid license key", http.StatusUnauthorized)
		return
	}
	if r.URL.Path != "/GeoLite2-City/download" {
		http.NotFound(w, r)
		return
	}
	switch r.URL.Query().Get("suffix") {
	case "tar.gz.sha256":
		sha := f.sha
		if sha == "" {
			sum := sha256.Sum256(f.archive)
			sha = hex.EncodeToString(sum[:])
		}
		_, _ = w.Write([]byte(sha + "  GeoLite2-City_20261222.tar.gz\n"))
	case "tar.gz":
		f.downloads++
		_, _ = w.Write(f.archive)
	default:
		http.NotFound(w, r)
	}
}

func geoipUpdater(t *testing.T, mm *fakeMaxMind) (*GeoipUpdater, *memGeoip) {
	t.Helper()
	srv := httptest.NewServer(mm)
	t.Cleanup(srv.Close)
	sealer := sealing.New("test-geoip-passphrase")
	key, _ := sealer.Seal("lic-key")
	store := &memGeoip{settings: repository.GeoipSettings{Enabled: true, Edition: "GeoLite2-City",
		AccountID: "42", LicenseKey: key, RefreshHours: 24}}
	u := NewGeoipUpdater(store, sealer, zap.NewNop())
	u.BaseURL = srv.URL
	return u, store
}

func TestTheGeoipDatabaseIsDownloadedCheckedAndKept(t *testing.T) {
	mmdb := fakeMMDB("records")
	mm := &fakeMaxMind{user: "42", pass: "lic-key",
		archive: tarGz(t, map[string][]byte{"GeoLite2-City_20261222/LICENSE.txt": []byte("l"),
			"GeoLite2-City_20261222/GeoLite2-City.mmdb": mmdb})}
	u, store := geoipUpdater(t, mm)
	ctx := context.Background()
	changed, err := u.Check(ctx, false)
	if err != nil || !changed {
		t.Fatalf("first check: %v %v", changed, err)
	}
	sum := sha256.Sum256(mmdb)
	if !bytes.Equal(store.data, mmdb) || store.current.SHA256 != hex.EncodeToString(sum[:]) ||
		store.current.Version != "20261222" || store.current.Edition != "GeoLite2-City" {
		t.Fatalf("stored %+v", store.current)
	}
	// MaxMind has nothing newer: the archive is not downloaded again
	if changed, err := u.Check(ctx, false); err != nil || changed || mm.downloads != 1 {
		t.Fatalf("second check: %v %v, %d downloads", changed, err, mm.downloads)
	}
	if store.checked[len(store.checked)-1] != "" {
		t.Fatalf("recorded %q", store.checked)
	}
}

func TestABadGeoipDownloadKeepsTheDatabaseInUse(t *testing.T) {
	good := tarGz(t, map[string][]byte{"GeoLite2-City_20261222/GeoLite2-City.mmdb": fakeMMDB("x")})
	for name, mm := range map[string]*fakeMaxMind{
		"wrong key":   {user: "42", pass: "other", archive: good},
		"wrong sum":   {user: "42", pass: "lic-key", archive: good, sha: strings.Repeat("0", 64)},
		"no database": {user: "42", pass: "lic-key", archive: tarGz(t, map[string][]byte{"x/README": []byte("r")})},
		"not a mmdb":  {user: "42", pass: "lic-key", archive: tarGz(t, map[string][]byte{"x/GeoLite2-City.mmdb": []byte("junk")})},
		"not a tar":   {user: "42", pass: "lic-key", archive: []byte("plain")},
	} {
		t.Run(name, func(t *testing.T) {
			u, store := geoipUpdater(t, mm)
			if _, err := u.Check(context.Background(), false); err == nil {
				t.Fatal("accepted")
			}
			if store.stores != 0 || len(store.checked) != 1 || store.checked[0] == "" {
				t.Fatalf("stores %d, recorded %q", store.stores, store.checked)
			}
			if strings.Contains(store.checked[0], "lic-key") {
				t.Fatalf("the license key in the error: %q", store.checked[0])
			}
		})
	}
}

func TestGeoipChecksNeedSettings(t *testing.T) {
	u, store := geoipUpdater(t, &fakeMaxMind{})
	store.settings.Enabled = false
	if changed, err := u.Check(context.Background(), true); err != nil || changed {
		t.Fatalf("disabled: %v %v", changed, err)
	}
	store.settings.Enabled = true
	store.settings.LicenseKey = ""
	if _, err := u.Check(context.Background(), true); err == nil || !strings.Contains(err.Error(), "license key") {
		t.Fatalf("no key: %v", err)
	}
}
