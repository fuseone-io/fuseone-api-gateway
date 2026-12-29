// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"unicode/utf8"

	egmw "github.com/fuseone/event-gateway/internal/middleware"
)

// Unmarshal validates the entire input, including anything after the first
// value. Check UTF-8 separately: encoding/json accepts invalid string bytes
// and RawMessage can pass them straight through to a broker.
func decodeMessageJSON(data []byte, dst any) error {
	if !utf8.Valid(data) {
		return errors.New("JSON must be valid UTF-8")
	}
	return json.Unmarshal(data, dst)
}

// Decode before contacting the broker. The limit includes whitespace.
func readMessageRequest(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		err = decodeMessageJSON(body, dst)
	}
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		egmw.WriteError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body over %d bytes", limit))
	} else {
		egmw.WriteError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
	}
	return false
}
