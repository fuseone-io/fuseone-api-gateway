// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

// Only omitting the header selects the default environment.
func TestEventAPIRefusesInvalidEnvironmentHeaders(t *testing.T) {
	f := newEventEnvHTTP(t)
	path := "/event-apis/" + f.id.String()
	w := f.do(t, "POST", path+"/deploy", uuid.Nil, nil)
	before := f.deployments(t)
	if w.Code != 200 || len(before) != 1 {
		t.Fatalf("default deployment: %d %s", w.Code, w.Body)
	}
	for name, values := range map[string][]string{
		"malformed": {"production"}, "zero": {uuid.Nil.String()}, "empty": {""}, "multiple": {f.src.String(), f.dst.String()},
	} {
		for _, action := range []string{"deploy", "undeploy"} {
			t.Run(action+"/"+name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, path+"/"+action, nil)
				for _, value := range values {
					req.Header.Add("X-Environment-ID", value)
				}
				rec := httptest.NewRecorder()
				f.r.ServeHTTP(rec, req)
				if rec.Code != 400 || errorCode(t, rec) != "INVALID_ENVIRONMENT_ID" {
					t.Errorf("status %d, want 400 INVALID_ENVIRONMENT_ID", rec.Code)
				}
				d := f.deployments(t)
				if len(d) != 1 || d[0].ID != before[0].ID || string(d[0].RouteIDs) != string(before[0].RouteIDs) {
					t.Errorf("deployment changed after rejected request, %d remaining", len(d))
				}
			})
		}
	}
}
