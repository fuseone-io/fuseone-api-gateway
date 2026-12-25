// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
)

type fakeGeoipSettings struct {
	s       repository.GeoipSettings
	current *repository.GeoipDatabase
}

func (f *fakeGeoipSettings) Settings(context.Context) (repository.GeoipSettings, error) {
	return f.s, nil
}
func (f *fakeGeoipSettings) SaveSettings(_ context.Context, s repository.GeoipSettings, withKey bool) error {
	if !withKey {
		s.LicenseKey = f.s.LicenseKey
	}
	f.s = s
	return nil
}
func (f *fakeGeoipSettings) Current(context.Context) (*repository.GeoipDatabase, error) {
	return f.current, nil
}

type fakeRefresher struct {
	forced int
	err    error
}

func (f *fakeRefresher) Check(_ context.Context, force bool) (bool, error) {
	if force {
		f.forced++
	}
	return f.err == nil, f.err
}

func geoipRouter(t *testing.T, sealer *sealing.Sealer) (*gin.Engine, *fakeGeoipSettings, *fakeRefresher) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store := &fakeGeoipSettings{s: repository.GeoipSettings{Edition: "GeoLite2-City", RefreshHours: 24}}
	ref := &fakeRefresher{}
	h := NewGeoipHandler(store, ref, sealer, &fakeAuditor{})
	r := gin.New()
	r.GET("/geoip", h.Get)
	r.PUT("/geoip", h.Update)
	r.POST("/geoip/refresh", h.Refresh)
	return r, store, ref
}

func TestTheGeoipLicenseKeyIsSealedAndNeverShown(t *testing.T) {
	sealer := sealing.New("test-geoip-handler")
	r, store, _ := geoipRouter(t, sealer)
	w := call(r, "PUT", "/geoip", `{"enabled":true,"edition":"GeoLite2-Country","account_id":"123456","license_key":"lic_SECRET","refresh_hours":12}`)
	if w.Code != http.StatusOK {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	if !sealing.IsSealed(store.s.LicenseKey) {
		t.Fatalf("stored %q", store.s.LicenseKey)
	}
	if plain, _ := sealer.Open(store.s.LicenseKey); plain != "lic_SECRET" {
		t.Fatalf("opened %q", plain)
	}
	if strings.Contains(w.Body.String(), "lic_SECRET") || strings.Contains(w.Body.String(), store.s.LicenseKey) {
		t.Fatalf("answered the key: %s", w.Body)
	}
	got := call(r, "GET", "/geoip", "")
	var body struct {
		Data struct {
			Settings struct {
				LicenseKeySet bool   `json:"license_key_set"`
				Edition       string `json:"edition"`
			} `json:"settings"`
			Editions []string `json:"editions"`
		} `json:"data"`
	}
	_ = json.Unmarshal(got.Body.Bytes(), &body)
	if !body.Data.Settings.LicenseKeySet || body.Data.Settings.Edition != "GeoLite2-Country" || len(body.Data.Editions) != 4 ||
		strings.Contains(got.Body.String(), store.s.LicenseKey) {
		t.Fatalf("get: %s", got.Body)
	}
	// without a key the one kept stays
	sealed := store.s.LicenseKey
	if w := call(r, "PUT", "/geoip", `{"enabled":true,"edition":"GeoLite2-City","account_id":"123456","refresh_hours":24}`); w.Code != http.StatusOK || store.s.LicenseKey != sealed {
		t.Fatalf("kept: %d %s", w.Code, w.Body)
	}
}

func TestGeoipSettingsAreChecked(t *testing.T) {
	r, _, _ := geoipRouter(t, sealing.New("test-geoip-handler"))
	for _, body := range []string{
		`{"enabled":true,"edition":"GeoLite2-City","account_id":"123456","refresh_hours":24}`, // no key yet
		`{"edition":"GeoLite2-ASN","account_id":"1","license_key":"k","refresh_hours":24}`,
		`{"edition":"GeoLite2-City","account_id":"12a","license_key":"k","refresh_hours":24}`,
		`{"edition":"GeoLite2-City","account_id":"1","license_key":"k","refresh_hours":0}`,
		`{"edition":"GeoLite2-City","account_id":"1","license_key":"k","refresh_hours":721}`,
		`not json`,
	} {
		if w := call(r, "PUT", "/geoip", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, w.Code)
		}
	}
	// without GATEWAY_CONFIG_KEY a key cannot be kept
	r, _, _ = geoipRouter(t, nil)
	if w := call(r, "PUT", "/geoip", `{"edition":"GeoLite2-City","account_id":"1","license_key":"k","refresh_hours":24}`); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "GATEWAY_CONFIG_KEY") {
		t.Fatalf("no sealer: %d %s", w.Code, w.Body)
	}
}

func TestAGeoipRefreshChecksNow(t *testing.T) {
	r, _, ref := geoipRouter(t, sealing.New("test-geoip-handler"))
	if w := call(r, "POST", "/geoip/refresh", ""); w.Code != http.StatusOK || ref.forced != 1 {
		t.Fatalf("refresh: %d %s", w.Code, w.Body)
	}
	ref.err = errors.New("MaxMind answered 401 Unauthorized")
	if w := call(r, "POST", "/geoip/refresh", ""); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "401") {
		t.Fatalf("failed refresh: %d %s", w.Code, w.Body)
	}
}
