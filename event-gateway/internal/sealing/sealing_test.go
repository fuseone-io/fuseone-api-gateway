// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package sealing

import "testing"

// vector was sealed by the backend (backend/internal/sealing) with the
// passphrase below: both must derive the same key.
const vector = "$sealed:v1:hBW54iYy5/EGbt0QGih0GsJT3/DJqYvrbcx6fUeEd21kNLrTGM+/JZU1OYs="

func TestOpenWhatTheBackendSealed(t *testing.T) {
	got, err := New("event-gateway-vector").Open(vector)
	if err != nil || got != "broker-secret-ü" {
		t.Fatalf("%q, %v", got, err)
	}
	if _, err := New("another key").Open(vector); err == nil {
		t.Fatal("opened with the wrong key")
	}
	for _, bad := range []string{"plain", "$sealed:v1:", "$sealed:v1:!!", "$sealed:v1:AAAA"} {
		if _, err := New("event-gateway-vector").Open(bad); err == nil {
			t.Errorf("%q opened", bad)
		}
	}
	if !IsSealed(vector) || IsSealed("plain") {
		t.Fatal("IsSealed")
	}
}
