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
