// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"fmt"
	"unicode/utf8"
)

// The lengths of users' columns (000001), in characters as PostgreSQL
// counts them: code points.
const (
	usernameMaxLength    = 100
	emailMaxLength       = 255
	displayNameMaxLength = 255
)

// accountField is a value to be written to a column of users.
type accountField struct {
	name  string
	value string
	max   int
}

// overLength tells the first field longer than its column, "" when none:
// refused before the write, never failed in it nor cut short.
func overLength(fields ...accountField) string {
	for _, f := range fields {
		if utf8.RuneCountInString(f.value) > f.max {
			return fmt.Sprintf("%s must be at most %d characters", f.name, f.max)
		}
	}
	return ""
}

func usernameField(v string) accountField { return accountField{"username", v, usernameMaxLength} }
func emailField(v string) accountField    { return accountField{"email", v, emailMaxLength} }
func displayNameField(v string) accountField {
	return accountField{"display_name", v, displayNameMaxLength}
}
