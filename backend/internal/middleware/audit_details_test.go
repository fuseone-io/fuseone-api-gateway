// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import "testing"

func TestAuditDetailsAreAlwaysJSON(t *testing.T) {
	for in, want := range map[string]string{
		"":                 `{}`,
		"   ":              `{}`,
		`{"a":1}`:          `{"a":1}`,
		`[1,2]`:            `[1,2]`,
		`"quoted"`:         `"quoted"`,
		"production-vault": `"production-vault"`,
		`{"broken"`:        `"{\"broken\""`,
	} {
		if got := auditDetails(in); got != want {
			t.Errorf("auditDetails(%q) = %s, want %s", in, got, want)
		}
	}
}

// Postgres refuses NUL in JSONB (SQLSTATE 22P05): the entry would be lost.
func TestAuditDetailsHaveNoNUL(t *testing.T) {
	for in, want := range map[string]string{
		"a\x00b":                 `"a\ufffdb"`,
		`{"k":"a\u0000b"}`:       `{"k":"a\ufffdb"}`,
		`{"a\u0000":["\u0000"]}`: `{"a\ufffd":["\ufffd"]}`,
		`{"k":"a\\u0000b"}`:      `{"k":"a\\u0000b"}`, // the text \u0000, not NUL
	} {
		if got := auditDetails(in); got != want {
			t.Errorf("auditDetails(%q) = %s, want %s", in, got, want)
		}
	}
}
