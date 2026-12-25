// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"
	"time"
)

func TestGeoipSettingsKeepTheirKeyUnlessGiven(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGeoipRepository(pool)
	ctx := context.Background()
	s, err := repo.Settings(ctx)
	if err != nil || s.Enabled || s.Edition != "GeoLite2-City" || s.RefreshHours != 24 || s.LicenseKey != "" {
		t.Fatalf("defaults: %+v %v", s, err)
	}
	s.Enabled, s.AccountID, s.LicenseKey, s.Edition = true, "123", "sealed:k1", "GeoLite2-Country"
	if err := repo.SaveSettings(ctx, s, true); err != nil {
		t.Fatal(err)
	}
	s.LicenseKey = ""
	s.RefreshHours = 12
	if err := repo.SaveSettings(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	got, _ := repo.Settings(ctx)
	if got.LicenseKey != "sealed:k1" || got.RefreshHours != 12 || got.Edition != "GeoLite2-Country" || !got.Enabled {
		t.Fatalf("saved: %+v", got)
	}
}

// One control plane replica checks per interval: the others find it claimed.
func TestAGeoipCheckIsClaimedOncePerInterval(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGeoipRepository(pool)
	ctx := context.Background()
	if ok, err := repo.Claim(ctx, false); err != nil || ok {
		t.Fatalf("disabled: %v %v", ok, err)
	}
	s, _ := repo.Settings(ctx)
	s.Enabled = true
	_ = repo.SaveSettings(ctx, s, false)
	if ok, _ := repo.Claim(ctx, false); !ok {
		t.Fatal("first claim refused")
	}
	if ok, _ := repo.Claim(ctx, false); ok {
		t.Fatal("claimed twice in the interval")
	}
	if ok, _ := repo.Claim(ctx, true); !ok {
		t.Fatal("a forced check refused")
	}
	if err := repo.RecordCheck(ctx, "401 Unauthorized"); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.Settings(ctx); got.LastError != "401 Unauthorized" || got.LastCheckAt == nil {
		t.Fatalf("recorded: %+v", got)
	}
	_, _ = pool.Exec(ctx, `UPDATE geoip_settings SET last_check_at = NOW() - INTERVAL '25 hours'`)
	if ok, _ := repo.Claim(ctx, false); !ok {
		t.Fatal("not claimed after the interval")
	}
}

func TestTheGeoipDatabaseIsReplacedWhole(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewGeoipRepository(pool)
	ctx := context.Background()
	if cur, err := repo.Current(ctx); err != nil || cur != nil {
		t.Fatalf("none yet: %+v %v", cur, err)
	}
	for _, v := range []struct{ version, sha, data string }{{"20261215", "aa", "old"}, {"20261222", "bb", "new!"}} {
		if err := repo.Store(ctx, GeoipDatabase{Edition: "GeoLite2-City", Version: v.version, SHA256: v.sha}, []byte(v.data)); err != nil {
			t.Fatal(err)
		}
	}
	cur, err := repo.Current(ctx)
	if err != nil || cur == nil || cur.SHA256 != "bb" || cur.Version != "20261222" || cur.Size != 4 ||
		time.Since(cur.FetchedAt) > time.Minute {
		t.Fatalf("current: %+v %v", cur, err)
	}
	data, err := repo.Data(ctx, "bb")
	if err != nil || string(data) != "new!" {
		t.Fatalf("data: %q %v", data, err)
	}
	if data, err := repo.Data(ctx, "aa"); err != nil || data != nil {
		t.Fatalf("a replaced database: %q %v", data, err)
	}
}

func TestAppliedRecordsTheGeoipDatabase(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "production")
	dp, _ := repo.Register(ctx, env, "edge-1", "01", time.Now().Add(time.Hour))
	_ = repo.Opened(ctx, dp.ID, Contact{Stream: "s", Addr: "10.0.0.5:1"})
	g := GeoipInUse{Type: "GeoLite2-City", BuildEpoch: 1766400000, SHA256: "bb"}
	if ok, err := repo.Applied(ctx, dp.ID, "10.0.0.5:1", Applied{Serving: 1, Geoip: g}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, _ := repo.BySerial(ctx, "01")
	if got.Geoip != g {
		t.Fatalf("geoip %+v", got.Geoip)
	}
}
