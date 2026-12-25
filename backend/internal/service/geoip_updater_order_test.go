// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"github.com/fuseone/api-gateway/internal/repository"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestALateDownloadNeverReplacesAnotherEdition(t *testing.T) {
	old := &fakeMaxMind{user: "42", pass: "lic-key", archive: tarGz(t, map[string][]byte{"db.mmdb": fakeMMDB("initial")})}
	u, store := geoipUpdater(t, old)
	started, finish := make(chan struct{}), make(chan struct{})
	delay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("suffix") == "tar.gz" {
			close(started)
			<-finish
		}
		old.ServeHTTP(w, r)
	}))
	defer delay.Close()
	u.BaseURL = delay.URL
	ctx := context.Background()
	done := make(chan error, 1)
	go func() { _, err := u.Check(ctx, false); done <- err }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("download did not start: %v", err)
	}
	store.mu.Lock()
	store.settings.Edition = "GeoLite2-Country"
	store.current = &repository.GeoipDatabase{Edition: "GeoLite2-Country", Version: "20261223", SHA256: "new"}
	store.data = fakeMMDB("new")
	store.mu.Unlock()
	close(finish)
	<-done
	got, _ := store.Current(ctx)
	if got.SHA256 != "new" {
		t.Fatalf("late download replaced current edition: %s %s", got.Edition, got.Version)
	}
}

func TestAnOlderReleaseIsNotInstalled(t *testing.T) {
	mm := &fakeMaxMind{user: "42", pass: "lic-key", archive: tarGz(t, map[string][]byte{"db.mmdb": fakeMMDB("earlier")})}
	u, store := geoipUpdater(t, mm)
	store.current = &repository.GeoipDatabase{Edition: "GeoLite2-City", Version: "20261223", SHA256: "new"}
	_, _ = u.Check(context.Background(), true)
	if store.current.SHA256 != "new" {
		t.Fatalf("changed 20261223 to %s", store.current.Version)
	}
}
