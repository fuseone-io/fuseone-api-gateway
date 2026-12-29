// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestEventAPIUpdateRejectsBlankSlug(t *testing.T) {
	f := newEventEnvHTTP(t)
	path := "/event-apis/" + f.id.String()
	for _, slug := range []string{"  ", ""} {
		w := f.do(t, http.MethodPut, path, uuid.Nil, map[string]string{"slug": slug})
		if w.Code != http.StatusBadRequest {
			t.Errorf("setting slug %q: HTTP %d, want 400", slug, w.Code)
		}
	}
	w := f.do(t, http.MethodDelete, path, uuid.Nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("delete: HTTP %d (%s), subsequent get: HTTP %d", w.Code, w.Body, f.do(t, http.MethodGet, path, uuid.Nil, nil).Code)
	}
}
