// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/gin-gonic/gin"
)

// The token and API definition schemas use exact field names and allow
// omission of optional fields, never null. Decode one top-level object
// and leave any extension fields alone. Callers check required fields.
func bindV1Object(c *gin.Context, fields map[string]any) error {
	var object map[string]json.RawMessage
	dec := json.NewDecoder(c.Request.Body)
	if dec.Decode(&object) != nil || object == nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("expected one JSON object")
	}
	for key, dest := range fields {
		if raw, ok := object[key]; ok && (string(raw) == "null" || json.Unmarshal(raw, dest) != nil) {
			return fmt.Errorf("invalid %s", key)
		}
	}
	return nil
}
