// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/middleware"
)

// An identity at a provider signs in to the account it was linked to, under
// the provider configuration and identity source it was linked with. A link
// is never made because an email address matches: only the account's owner,
// signed in and confirming the password, links an identity to an existing
// account.

const noLinkedAccount = "no account linked to this oidc identity; contact an administrator"

// identity registers an OIDC provider whose userinfo names subject sub with
// the given email, marked as verified.
func identity(t *testing.T, f *authFixture, sub, email string) *tokenCalls {
	t.Helper()
	calls := &tokenCalls{}
	f.provider(t, idp(t, calls.handler, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": sub, "email": email, "email_verified": true, "name": "Someone"})
	}))
	return calls
}

// signedIn serves the link route as the given user, as the JWT middleware
// would.
func (f *authFixture) signedIn(user uuid.UUID) {
	o := f.oauthHandler
	f.router.POST("/as/"+user.String()+"/oauth/:provider/link", func(c *gin.Context) {
		c.Set(string(middleware.UserIDKey), user)
		o.Link(c)
	})
}

func (f *authFixture) startLink(t *testing.T, user uuid.UUID, body map[string]string) (answer, map[string]string) {
	t.Helper()
	got := f.do(t, http.MethodPost, "/as/"+user.String()+"/oauth/oidc/link", body)
	var out struct {
		Data struct {
			State   string `json:"state"`
			Binding string `json:"binding"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(got.body), &out)
	return got, map[string]string{"code": "c", "state": out.Data.State, "binding": out.Data.Binding, "redirect_uri": consoleCallback}
}

func linkCount(t *testing.T, f *authFixture) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM user_oauth_links`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func userCount(t *testing.T, f *authFixture) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM users`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func setAutoCreate(t *testing.T, f *authFixture) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `UPDATE oauth_providers SET auto_create_users = true`); err != nil {
		t.Fatal(err)
	}
}

func TestOAuthNeverLinksByEmail(t *testing.T) {
	for _, autoCreate := range []bool{false, true} {
		t.Run(map[bool]string{false: "without auto-create", true: "with auto-create"}[autoCreate], func(t *testing.T) {
			f := newAuthFixture(t)
			f.user(t, "ana", "right-password", true)
			identity(t, f, "someone-else", "ana@example.test")
			if autoCreate {
				setAutoCreate(t, f)
			}
			users := userCount(t, f)
			expect(t, f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc")), http.StatusUnauthorized, noLinkedAccount)
			if linkCount(t, f) != 0 || userCount(t, f) != users {
				t.Fatal("a matching email address linked or created an account")
			}
		})
	}
}

func TestOAuthAutoCreateLinksTheNewAccount(t *testing.T) {
	f := newAuthFixture(t)
	identity(t, f, "new-subject", "new@example.test")
	setAutoCreate(t, f)
	first := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
	if first.status != http.StatusOK || linkCount(t, f) != 1 {
		t.Fatalf("auto-create: %d %s", first.status, first.body)
	}
	users := userCount(t, f)
	again := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
	if again.status != http.StatusOK || userCount(t, f) != users {
		t.Fatalf("the second sign-in did not use the link: %d %s", again.status, again.body)
	}
}

func TestOAuthLinksNeedTheirConfiguration(t *testing.T) {
	t.Run("a link from before identity sources", func(t *testing.T) {
		f := newAuthFixture(t)
		u := f.user(t, "ana", "right-password", true)
		identity(t, f, "sample", "ana@example.test")
		if _, err := f.pool.Exec(context.Background(),
			`INSERT INTO user_oauth_links (user_id, provider, provider_uid, email) VALUES ($1, 'oidc', 'sample', 'ana@example.test')`, u.ID); err != nil {
			t.Fatal(err)
		}
		expect(t, f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc")), http.StatusUnauthorized, noLinkedAccount)
	})

	t.Run("a provider that now asks another identity source", func(t *testing.T) {
		f := newAuthFixture(t)
		u := f.user(t, "ana", "right-password", true)
		identity(t, f, "sample", "ana@example.test")
		f.signedIn(u.ID)
		_, cb := f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback, "password": "right-password"})
		if got := f.do(t, http.MethodPost, "/oauth/oidc/callback", cb); got.status != http.StatusOK {
			t.Fatalf("link: %d %s", got.status, got.body)
		}
		// The same subject, now answered by another userinfo address.
		other := idp(t, grant, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"sub":"sample"}`))
		})
		if _, err := f.pool.Exec(context.Background(),
			`UPDATE oauth_providers SET extra_config = jsonb_set(extra_config::jsonb, '{userinfo_url}', to_jsonb($1::text))`,
			other.URL+"/userinfo"); err != nil {
			t.Fatal(err)
		}
		expect(t, f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc")), http.StatusUnauthorized, noLinkedAccount)
	})

	t.Run("a provider configuration that was replaced", func(t *testing.T) {
		f := newAuthFixture(t)
		u := f.user(t, "ana", "right-password", true)
		identity(t, f, "sample", "ana@example.test")
		f.signedIn(u.ID)
		_, cb := f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback, "password": "right-password"})
		if got := f.do(t, http.MethodPost, "/oauth/oidc/callback", cb); got.status != http.StatusOK {
			t.Fatalf("link: %d %s", got.status, got.body)
		}
		if _, err := f.pool.Exec(context.Background(), `DELETE FROM oauth_providers`); err != nil {
			t.Fatal(err)
		}
		if linkCount(t, f) != 0 {
			t.Fatal("links outlived their provider configuration")
		}
	})
}

func TestOAuthLinkNeedsTheSignedInOwner(t *testing.T) {
	f := newAuthFixture(t)
	u := f.user(t, "ana", "right-password", true)
	identity(t, f, "sample", "elsewhere@example.test")
	f.signedIn(u.ID)

	got, _ := f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback, "password": "wrong-password"})
	expect(t, got, http.StatusUnauthorized, "invalid credentials")
	got, _ = f.startLink(t, u.ID, map[string]string{"redirect_uri": "https://evil.example.test/cb", "password": "right-password"})
	expect(t, got, http.StatusBadRequest, "redirect_uri is not allowed")
	got, _ = f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback})
	expect(t, got, http.StatusBadRequest, "Invalid request body")
	if n := countAttempts(t, f); n != 0 {
		t.Fatalf("refused links stored %d attempts", n)
	}

	got, cb := f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback, "password": "right-password"})
	if got.status != http.StatusOK {
		t.Fatalf("link start: %d %s", got.status, got.body)
	}
	var out struct {
		Data struct {
			User struct {
				ID uuid.UUID `json:"id"`
			} `json:"user"`
		} `json:"data"`
	}
	done := f.do(t, http.MethodPost, "/oauth/oidc/callback", cb)
	if done.status != http.StatusOK || json.Unmarshal([]byte(done.body), &out) != nil || out.Data.User.ID != u.ID {
		t.Fatalf("link: %d %s", done.status, done.body)
	}
	// From now on the identity signs in to this account.
	again := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
	if again.status != http.StatusOK || json.Unmarshal([]byte(again.body), &out) != nil || out.Data.User.ID != u.ID {
		t.Fatalf("sign-in with the link: %d %s", again.status, again.body)
	}
}

func TestOAuthLinkAsksTheSecondFactor(t *testing.T) {
	f := newAuthFixture(t)
	u := f.user(t, "ana", "right-password", true)
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE users SET totp_enabled = true, totp_secret = 'JBSWY3DPEHPK3PXP' WHERE id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}
	identity(t, f, "sample", "ana@example.test")
	f.signedIn(u.ID)
	got, _ := f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback, "password": "right-password"})
	expect(t, got, http.StatusUnauthorized, "totp_required")
	got, _ = f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback, "password": "right-password", "totp_code": "000000"})
	expect(t, got, http.StatusUnauthorized, "invalid TOTP code")
}

func TestOAuthLinkNeedsAPassword(t *testing.T) {
	f := newAuthFixture(t)
	u := f.user(t, "ana", "right-password", true)
	if _, err := f.pool.Exec(context.Background(), `UPDATE users SET password_hash = NULL WHERE id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}
	identity(t, f, "sample", "ana@example.test")
	f.signedIn(u.ID)
	got, _ := f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback, "password": "anything"})
	expect(t, got, http.StatusUnauthorized, "invalid credentials")
}

func TestOAuthLinkKeepsAnIdentityToOneAccount(t *testing.T) {
	f := newAuthFixture(t)
	ana := f.user(t, "ana", "right-password", true)
	bia := f.user(t, "bia", "right-password", true)
	identity(t, f, "sample", "ana@example.test")
	f.signedIn(ana.ID)
	f.signedIn(bia.ID)
	_, cb := f.startLink(t, ana.ID, map[string]string{"redirect_uri": consoleCallback, "password": "right-password"})
	if got := f.do(t, http.MethodPost, "/oauth/oidc/callback", cb); got.status != http.StatusOK {
		t.Fatalf("link: %d %s", got.status, got.body)
	}
	_, cb = f.startLink(t, bia.ID, map[string]string{"redirect_uri": consoleCallback, "password": "right-password"})
	expect(t, f.do(t, http.MethodPost, "/oauth/oidc/callback", cb), http.StatusUnauthorized,
		"this identity is already linked to another account")
	if linkCount(t, f) != 1 {
		t.Fatal("the identity was linked twice")
	}
}

func TestOAuthLinkOfADisabledAccount(t *testing.T) {
	f := newAuthFixture(t)
	u := f.user(t, "ana", "right-password", true)
	identity(t, f, "sample", "ana@example.test")
	f.signedIn(u.ID)
	_, cb := f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback, "password": "right-password"})
	if _, err := f.pool.Exec(context.Background(), `UPDATE users SET is_active = false WHERE id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}
	expect(t, f.do(t, http.MethodPost, "/oauth/oidc/callback", cb), http.StatusUnauthorized, "linked user not found or disabled")
	if linkCount(t, f) != 0 {
		t.Fatal("a disabled account got a link")
	}
}

func TestOAuthLinkWriteFailure(t *testing.T) {
	f := newAuthFixture(t)
	u := f.user(t, "ana", "right-password", true)
	identity(t, f, "sample", "ana@example.test")
	f.signedIn(u.ID)
	_, cb := f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback, "password": "right-password"})
	// Only the link write fails, on this test's disposable database.
	if _, err := f.pool.Exec(context.Background(), `ALTER TABLE user_oauth_links ADD CHECK (FALSE)`); err != nil {
		t.Fatal(err)
	}
	expectInternal(t, f, f.do(t, http.MethodPost, "/oauth/oidc/callback", cb), http.StatusInternalServerError, "internal error")
}

func TestOAuthProvisioningIsAtomic(t *testing.T) {
	f := newAuthFixture(t)
	identity(t, f, "new", "new@example.test")
	setAutoCreate(t, f)
	before := userCount(t, f)
	if _, err := f.pool.Exec(context.Background(), `ALTER TABLE user_oauth_links ADD CHECK (FALSE)`); err != nil {
		t.Fatal(err)
	}
	expectInternal(t, f, f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc")), http.StatusInternalServerError, "internal error")
	if userCount(t, f) != before || linkCount(t, f) != 0 {
		t.Fatal("failed provisioning left a local account or link")
	}
}

func TestOAuthAttemptUsesOriginalConfiguration(t *testing.T) {
	for _, change := range []string{"update", "replace", "disabled", "unknown"} {
		t.Run(change, func(t *testing.T) {
			f := newAuthFixture(t)
			calls := linkedProvider(t, f)
			cb := f.begin(t, "oidc")
			ctx := context.Background()
			provider, err := f.oauth.GetByProvider(ctx, "oidc")
			if err != nil {
				t.Fatal(err)
			}
			slug := "oidc"
			switch change {
			case "update":
				provider.ClientID = "changed"
				err = f.oauth.Update(ctx, provider)
			case "replace":
				if err = f.oauth.Delete(ctx, provider.ID); err == nil {
					err = f.oauth.Create(ctx, provider)
				}
			case "disabled":
				provider.IsEnabled = false
				err = f.oauth.Update(ctx, provider)
			case "unknown":
				slug = "other"
			}
			if err != nil {
				t.Fatal(err)
			}
			got := f.do(t, http.MethodPost, "/oauth/"+slug+"/callback", cb)
			if got.status != http.StatusUnauthorized || calls.count() != 0 || countAttempts(t, f) != 0 {
				t.Fatalf("want one consumed attempt and no exchange, got status=%d, calls=%d, remaining=%d", got.status, calls.count(), countAttempts(t, f))
			}
		})
	}
}
