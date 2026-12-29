// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Errors are JSON, {"error": {"code", "message"}}, with the code named
// after the status, and messages escaped.
func TestWriteError(t *testing.T) {
	for status, code := range map[int]string{
		http.StatusBadRequest:            "invalid_request",
		http.StatusUnauthorized:          "unauthorized",
		http.StatusForbidden:             "forbidden",
		http.StatusNotFound:              "not_found",
		http.StatusMethodNotAllowed:      "method_not_allowed",
		http.StatusConflict:              "conflict",
		http.StatusRequestEntityTooLarge: "payload_too_large",
		http.StatusUnprocessableEntity:   "schema_validation_failed",
		http.StatusUpgradeRequired:       "upgrade_required",
		http.StatusInternalServerError:   "internal_error",
		http.StatusNotImplemented:        "not_supported",
		http.StatusBadGateway:            "broker_error",
		http.StatusServiceUnavailable:    "unavailable",
		http.StatusTeapot:                "error",
	} {
		rec := httptest.NewRecorder()
		WriteError(rec, status, `bad "quote" \ and line
break`)
		if rec.Code != status || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%d: %d %q", status, rec.Code, rec.Header().Get("Content-Type"))
		}
		var body struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%d: %v in %s", status, err, rec.Body)
		}
		if body.Error.Code != code || body.Error.Message != "bad \"quote\" \\ and line\nbreak" {
			t.Fatalf("%d: %+v", status, body.Error)
		}
	}
}
