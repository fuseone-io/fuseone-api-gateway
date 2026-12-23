// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

type fakeDataPlaneStore struct {
	env     uuid.UUID
	dps     []repository.DataPlane
	revoked []string
}

func (f *fakeDataPlaneStore) List(_ context.Context, env uuid.UUID) ([]repository.DataPlane, error) {
	if env != f.env {
		panic("wrong environment")
	}
	return f.dps, nil
}

func (f *fakeDataPlaneStore) Revoke(_ context.Context, env uuid.UUID, name string) ([]string, error) {
	if env != f.env {
		panic("wrong environment")
	}
	for i, d := range f.dps {
		if d.Name == name && d.RevokedAt == nil {
			now := time.Now()
			f.dps[i].RevokedAt = &now
			f.revoked = append(f.revoked, name)
			return []string{d.CertSerial}, nil
		}
	}
	return nil, nil
}

type fakeRevisions struct{ rev int64 }

func (f fakeRevisions) Revision(context.Context, uuid.UUID) (int64, error) { return f.rev, nil }

func TestDataPlanesAreListedAndRevoked(t *testing.T) {
	gin.SetMode(gin.TestMode)
	env := uuid.New()
	seen := time.Now().Add(-30 * time.Second)
	store := &fakeDataPlaneStore{env: env, dps: []repository.DataPlane{
		{Name: "edge-1", CertSerial: "aa", LastSeenAt: &seen, LastRevision: 41},
		{Name: "edge-2", CertSerial: "bb"},
	}}
	audit := &fakeAuditor{}
	h := NewDataPlaneHandler(store, fakeRevisions{42},
		func(context.Context, uuid.UUID) (uuid.UUID, error) { return env, nil }, audit)
	r := gin.New()
	r.GET("/data-planes", h.List)
	r.POST("/data-planes/:name/revoke", h.Revoke)

	w := call(r, "GET", "/data-planes", "")
	var out struct {
		Data struct {
			Revision   int64 `json:"revision"`
			DataPlanes []struct {
				Name         string `json:"name"`
				LastRevision int64  `json:"last_revision"`
			} `json:"data_planes"`
		}
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != http.StatusOK || out.Data.Revision != 42 || len(out.Data.DataPlanes) != 2 ||
		out.Data.DataPlanes[0].LastRevision != 41 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	// an empty registry lists as [], not null
	empty := NewDataPlaneHandler(&fakeDataPlaneStore{env: env}, fakeRevisions{0},
		func(context.Context, uuid.UUID) (uuid.UUID, error) { return env, nil }, audit)
	r2 := gin.New()
	r2.GET("/data-planes", empty.List)
	if w := call(r2, "GET", "/data-planes", ""); !strings.Contains(w.Body.String(), `"data_planes":[]`) {
		t.Fatalf("empty list: %s", w.Body)
	}

	if w = call(r, "POST", "/data-planes/edge-1/revoke", ""); w.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	if len(store.revoked) != 1 || store.revoked[0] != "edge-1" {
		t.Fatalf("revoked %v", store.revoked)
	}
	if w = call(r, "POST", "/data-planes/edge-1/revoke", ""); w.Code != http.StatusNotFound {
		t.Fatalf("revoking twice: %d", w.Code)
	}
	if got := strings.Join(audit.actions, ","); got != "REVOKE" {
		t.Fatalf("audit %s", got)
	}
}
