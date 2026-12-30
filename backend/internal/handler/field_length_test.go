// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

// Values as long as users' columns (000001) allow, counted as PostgreSQL
// counts them: in code points, never in bytes or in what reads as one
// character. A woman technologist (👩‍💻) is three code points.
var (
	name255  = strings.Repeat("👩‍💻", 85)
	name256  = name255 + "a"
	login100 = strings.Repeat("😀", 100)
	login101 = login100 + "😀"
	email255 = strings.Repeat("ü", 243) + "@example.com"
	email256 = "ü" + email255
)

func TestTheLengthsAreCodePoints(t *testing.T) {
	for _, c := range []struct {
		value string
		want  int
	}{{name255, 255}, {name256, 256}, {login100, 100}, {login101, 101}, {email255, 255}, {email256, 256}} {
		if got := utf8.RuneCountInString(c.value); got != c.want {
			t.Fatalf("fixture of %d code points has %d", c.want, got)
		}
	}
}

// tooLong checks a 400 that tells the field, and nothing of the database.
func tooLong(t *testing.T, w *httptest.ResponseRecorder, what, field string) {
	t.Helper()
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), field) {
		t.Errorf("%s: %d %s, want 400 naming %s", what, w.Code, w.Body, field)
	}
	if body := strings.ToLower(w.Body.String()); strings.Contains(body, "varying") || strings.Contains(body, "sqlstate") {
		t.Errorf("%s: the answer tells the database: %s", what, w.Body)
	}
}

func TestAdminCreateTakesTheColumnLengths(t *testing.T) {
	p := newAdminAPI(t)
	developer := roleID(t, p.pool, "developer")
	create := func(username, email, name string) *httptest.ResponseRecorder {
		return p.do("POST", "/api/users", gin.H{"username": username, "email": email, "display_name": name,
			"password": "secret-1", "role_id": developer, "is_active": true})
	}
	for _, c := range []struct{ username, email, name string }{
		{login100, "a@example.com", "A"},
		{"b", email255, "B"},
		{"c", "c@example.com", name255},
	} {
		if w := create(c.username, c.email, c.name); w.Code != http.StatusCreated {
			t.Fatalf("creating at the limits: %d %s", w.Code, w.Body)
		}
		var n int
		if err := p.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM users WHERE username = $1 AND email = $2
			AND display_name = $3`, c.username, c.email, c.name).Scan(&n); err != nil || n != 1 {
			t.Fatalf("stored as sent: %d %v", n, err)
		}
	}
	for _, c := range []struct{ what, username, email, name, field string }{
		{"username", login101, "d@example.com", "D", "username"},
		{"email", "e", email256, "E", "email"},
		{"display name", "f", "f@example.com", name256, "display_name"},
	} {
		tooLong(t, create(c.username, c.email, c.name), c.what, c.field)
	}
	var n int
	if err := p.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM users WHERE username IN ($1, 'e', 'f')`, login101).Scan(&n); err != nil || n != 0 {
		t.Fatalf("refused accounts created: %d %v", n, err)
	}
}

func TestAdminEditTakesTheColumnLengths(t *testing.T) {
	p := newAdminAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	before := readAccount(t, p.pool, ana)
	for _, c := range []struct {
		what  string
		body  gin.H
		field string
	}{
		{"username", gin.H{"username": login101}, "username"},
		{"email", gin.H{"email": email256}, "email"},
		{"display name", gin.H{"display_name": name256}, "display_name"},
		{"one field of several", gin.H{"username": "ana.lima", "display_name": name256}, "display_name"},
	} {
		tooLong(t, p.do("PUT", "/api/users/"+ana.String(), c.body), c.what, c.field)
	}
	if got := readAccount(t, p.pool, ana); got != before {
		t.Fatalf("a refused edit changed the account: %+v", got)
	}
	// measured as written: spaces trimmed away do not count
	w := p.do("PUT", "/api/users/"+ana.String(), gin.H{"username": login100, "email": email255, "display_name": " " + name255 + " "})
	if w.Code != http.StatusOK {
		t.Fatalf("editing at the limits: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got.Username != login100 || got.Email != email255 || got.Name != name255 {
		t.Fatalf("not stored as sent: %+v", got)
	}
}

func TestProfileEditTakesTheColumnLengths(t *testing.T) {
	p := newProfileAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	before := readAccount(t, p.pool, ana)
	tooLong(t, p.put(ana, gin.H{"display_name": name256}), "display name", "display_name")
	tooLong(t, p.put(ana, gin.H{"display_name": "Ana", "email": email256}), "email", "email")
	if got := readAccount(t, p.pool, ana); got != before {
		t.Fatalf("a refused edit changed the account: %+v", got)
	}
	if w := p.put(ana, gin.H{"display_name": name255, "email": email255}); w.Code != http.StatusOK {
		t.Fatalf("editing at the limits: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got.Name != name255 || got.Email != email255 {
		t.Fatalf("not stored as sent: %+v", got)
	}
	// an empty email still clears it
	if w := p.put(ana, gin.H{"display_name": name255, "email": ""}); w.Code != http.StatusOK || readAccount(t, p.pool, ana).Email != "<none>" {
		t.Fatalf("clearing the email: %d %s", w.Code, w.Body)
	}
}

func TestPortalProfileEditTakesTheColumnLengths(t *testing.T) {
	p := newPortalRoutes(t)
	token := p.token(p.ana, "portal:read")
	before := readAccount(t, p.pool, p.ana)
	tooLong(t, p.call(token, "PUT", "/api/portal/my/profile", gin.H{"display_name": name256}), "display name", "display_name")
	tooLong(t, p.call(token, "PUT", "/api/portal/my/profile", gin.H{"email": email256}), "email", "email")
	if got := readAccount(t, p.pool, p.ana); got != before {
		t.Fatalf("a refused edit changed the account: %+v", got)
	}
	if w := p.call(token, "PUT", "/api/portal/my/profile", gin.H{"display_name": name255, "email": email255}); w.Code != http.StatusOK {
		t.Fatalf("editing at the limits: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, p.ana); got.Name != name255 || got.Email != email255 {
		t.Fatalf("not stored as sent: %+v", got)
	}
	// empty fields still keep what is stored
	if w := p.call(token, "PUT", "/api/portal/my/profile", gin.H{"display_name": "", "email": ""}); w.Code != http.StatusOK {
		t.Fatalf("an empty edit: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, p.ana); got.Name != name255 || got.Email != email255 {
		t.Fatalf("an empty edit changed the account: %+v", got)
	}
}

func (p *registration) registerAs(username, email, fullName string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(gin.H{"username": username, "email": email, "password": "secret-123", "full_name": fullName})
	req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.r.ServeHTTP(w, req)
	return w
}

func TestRegisterTakesTheColumnLengths(t *testing.T) {
	p := newRegistration(t)
	// The API accepts ü in the local part. Check the limit for both ASCII and multibyte addresses.
	ascii255 := strings.Repeat("a", 243) + "@example.com"
	for _, c := range []struct{ what, username, email, name string }{
		{"username", strings.Repeat("😀", 50), "a@example.com", "A"},
		{"ASCII email", "bob", ascii255, "B"},
		{"Unicode email", "mia", email255, "M"},
		{"full name", "cid", "c@example.com", name255},
	} {
		if w := p.registerAs(c.username, c.email, c.name); w.Code != http.StatusCreated {
			t.Fatalf("%s at the limit: %d %s", c.what, w.Code, w.Body)
		}
		if n := p.count(`SELECT COUNT(*) FROM users WHERE username = $1 AND email = $2 AND display_name = $3`,
			c.username, c.email, c.name); n != 1 {
			t.Fatalf("%s: not stored as sent", c.what)
		}
	}
	for _, c := range []struct{ what, username, email, name string }{
		{"username", strings.Repeat("😀", 51), "d@example.com", "D"},
		{"ASCII email", "eve", "a" + ascii255, "E"},
		{"Unicode email", "zoe", email256, "Z"},
		{"full name", "fay", "f@example.com", name256},
	} {
		w := p.registerAs(c.username, c.email, c.name)
		var got struct {
			Error struct{ Message string }
		}
		if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Error.Message != "Invalid request body" {
			t.Errorf("%s over the limit: status %d, want 400 with the public validation message", c.what, w.Code)
		}
	}
	if n := p.count(`SELECT COUNT(*) FROM users WHERE email IN ('d@example.com', 'a' || $1, $2, 'f@example.com')`, ascii255, email256); n != 0 {
		t.Fatalf("refused accounts created: %d", n)
	}
}
