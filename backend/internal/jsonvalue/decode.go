// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package jsonvalue decodes resource documents without rounding their numbers.
package jsonvalue

import (
	"bytes"
	"encoding/json"
	"errors"
)

// Decode reads one JSON value, retaining the original numbers in interface fields.
func Decode(raw []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if len(bytes.Trim(raw[d.InputOffset():], " \n\r\t")) != 0 {
		return errors.New("unexpected data after JSON value")
	}
	return nil
}
