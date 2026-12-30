// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/service"
)

// A sign-in completes only the attempt this server started, once, in the
// browser that started it, for the same provider and the same allowed
// return address, before it expires.

const attemptRefused = "the sign-in attempt is invalid or has expired; start again"

// tokenCalls records what reached the provider's token endpoint.
type tokenCalls struct {
	mu    sync.Mutex
	forms []url.Values
}

func (c *tokenCalls) handler(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	c.mu.Lock()
	c.forms = append(c.forms, r.PostForm)
	c.mu.Unlock()
	grant(w, r)
}

func (c *tokenCalls) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.forms)
}

// linkedProvider registers an OIDC provider whose identity "sample" belongs
// to an active account, so a valid attempt signs in.
func linkedProvider(t *testing.T, f *authFixture) *tokenCalls {
	t.Helper()
	calls := &tokenCalls{}
	f.provider(t, idp(t, calls.handler, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sub":"sample","email":"sample@example.test"}`))
	}))
	u := f.user(t, "sample", "right-password", true)
	p, err := f.oauth.GetByProvider(context.Background(), "oidc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.oauth.LinkIdentity(context.Background(), &model.UserOAuthLink{
		UserID: u.ID, Provider: "oidc", ProviderID: p.ID, IdentitySource: service.OAuthIdentitySource(p),
		ProviderUID: "sample", Email: "sample@example.test",
	}); err != nil {
		t.Fatal(err)
	}
	return calls
}

func authorizeURL(t *testing.T, f *authFixture, redirect string) (answer, *url.URL) {
	t.Helper()
	got := f.do(t, http.MethodGet, "/oauth/oidc/authorize?redirect_uri="+url.QueryEscape(redirect), nil)
	var out struct {
		Data struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(got.body), &out)
	u, _ := url.Parse(out.Data.URL)
	return got, u
}

func countAttempts(t *testing.T, f *authFixture) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM oauth_login_attempts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOAuthAuthorizeAllowsOnlyListedReturns(t *testing.T) {
	f := newAuthFixture(t)
	linkedProvider(t, f)

	for _, redirect := range []string{
		"https://evil.example.test/cb",
		consoleCallback + "/",
		consoleCallback + "?next=/",
		"HTTPS://console.example.test/cb",
		"",
	} {
		got, _ := authorizeURL(t, f, redirect)
		if got.status != http.StatusBadRequest {
			t.Fatalf("%q: %d %s", redirect, got.status, got.body)
		}
	}
	if n := countAttempts(t, f); n != 0 {
		t.Fatalf("refused authorizations stored %d attempts", n)
	}

	got, u := authorizeURL(t, f, consoleCallback)
	if got.status != http.StatusOK || u == nil {
		t.Fatalf("listed return refused: %d %s", got.status, got.body)
	}
	q := u.Query()
	if q.Get("redirect_uri") != consoleCallback || q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "" || len(q.Get("state")) < 43 {
		t.Fatalf("authorization request %s", u)
	}
}

func TestOAuthCallbackCompletesTheStartedAttempt(t *testing.T) {
	f := newAuthFixture(t)
	calls := linkedProvider(t, f)

	// The binding is only in the authorize answer, never in the provider's URL.
	got := f.do(t, http.MethodGet, "/oauth/oidc/authorize?redirect_uri="+url.QueryEscape(consoleCallback), nil)
	var out struct {
		Data struct {
			URL, State, Binding string
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(got.body), &out); err != nil || out.Data.Binding == "" {
		t.Fatalf("authorize: %s", got.body)
	}
	if pu, _ := url.Parse(out.Data.URL); pu.Query().Get("state") != out.Data.State {
		t.Fatal("the state in the answer is not the one sent to the provider")
	}
	for _, v := range []string{out.Data.URL, out.Data.State} {
		if strings.Contains(v, out.Data.Binding) {
			t.Fatal("the binding travels to the provider")
		}
	}
	cb := map[string]string{"code": "c", "state": out.Data.State, "binding": out.Data.Binding, "redirect_uri": consoleCallback}
	if got := f.do(t, http.MethodPost, "/oauth/oidc/callback", cb); got.status != http.StatusOK {
		t.Fatalf("valid attempt refused: %d %s", got.status, got.body)
	}
	if calls.count() != 1 {
		t.Fatalf("token endpoint called %d times", calls.count())
	}
	form := calls.forms[0]
	pu, _ := url.Parse(out.Data.URL)
	sum := sha256.Sum256([]byte(form.Get("code_verifier")))
	if form.Get("code_verifier") == "" || base64.RawURLEncoding.EncodeToString(sum[:]) != pu.Query().Get("code_challenge") {
		t.Fatal("the code exchange does not prove the PKCE challenge")
	}
	if form.Get("redirect_uri") != consoleCallback {
		t.Fatalf("exchange redirect_uri %q", form.Get("redirect_uri"))
	}

	// The attempt is spent.
	expect(t, f.do(t, http.MethodPost, "/oauth/oidc/callback", cb), http.StatusUnauthorized, attemptRefused)
	if calls.count() != 1 {
		t.Fatal("a replayed attempt reached the provider")
	}
}

func TestOAuthCallbackRefusesOtherAttempts(t *testing.T) {
	cases := []struct {
		name string
		// spent: the refusal also spends the started attempt.
		spent  bool
		change func(t *testing.T, f *authFixture, cb map[string]string) string
	}{
		{"an unknown state", false, func(_ *testing.T, _ *authFixture, cb map[string]string) string {
			cb["state"] = "not-a-state-this-server-issued"
			return "oidc"
		}},
		{"another browser", true, func(_ *testing.T, _ *authFixture, cb map[string]string) string {
			cb["binding"] = "another-browser"
			return "oidc"
		}},
		{"another listed return", true, func(_ *testing.T, _ *authFixture, cb map[string]string) string {
			cb["redirect_uri"] = otherCallback
			return "oidc"
		}},
		{"another provider", true, func(t *testing.T, f *authFixture, _ map[string]string) string {
			if err := f.oauth.Create(context.Background(), &model.OAuthProvider{
				Provider: "github", DisplayName: "Other", ClientID: "c", ClientSecret: "s",
				ExtraConfig: []byte(`{}`), IsEnabled: true,
			}); err != nil {
				t.Fatal(err)
			}
			return "github"
		}},
		{"an expired attempt", true, func(t *testing.T, f *authFixture, _ map[string]string) string {
			if _, err := f.pool.Exec(context.Background(),
				`UPDATE oauth_login_attempts SET expires_at = now() - interval '1 second'`); err != nil {
				t.Fatal(err)
			}
			return "oidc"
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAuthFixture(t)
			calls := linkedProvider(t, f)
			cb := f.begin(t, "oidc")
			good := map[string]string{}
			for k, v := range cb {
				good[k] = v
			}
			provider := c.change(t, f, cb)
			expect(t, f.do(t, http.MethodPost, "/oauth/"+provider+"/callback", cb), http.StatusUnauthorized, attemptRefused)
			if calls.count() != 0 {
				t.Fatal("a refused attempt reached the provider")
			}
			if f.logs.Len() != 0 {
				t.Fatalf("refusals were logged: %v", f.logs.All())
			}
			// A refusal of the attempt itself spends it: it cannot be retried
			// with the right values after a guess.
			got := f.do(t, http.MethodPost, "/oauth/oidc/callback", good)
			if c.spent {
				expect(t, got, http.StatusUnauthorized, attemptRefused)
			} else if got.status != http.StatusOK {
				t.Fatalf("the started attempt was spent: %d %s", got.status, got.body)
			}
		})
	}
}

func TestOAuthCallbackNeedsTheWholeAttempt(t *testing.T) {
	f := newAuthFixture(t)
	calls := linkedProvider(t, f)
	for _, missing := range []string{"state", "binding", "redirect_uri", "code"} {
		cb := f.begin(t, "oidc")
		delete(cb, missing)
		expect(t, f.do(t, http.MethodPost, "/oauth/oidc/callback", cb), http.StatusBadRequest, "Invalid request body")
	}
	if calls.count() != 0 {
		t.Fatal("an incomplete callback reached the provider")
	}
}

func TestOAuthAttemptsExpireFromStorage(t *testing.T) {
	f := newAuthFixture(t)
	linkedProvider(t, f)
	f.begin(t, "oidc")
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE oauth_login_attempts SET expires_at = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	f.begin(t, "oidc")
	if n := countAttempts(t, f); n != 1 {
		t.Fatalf("expired attempts kept: %d rows", n)
	}
}

func TestOAuthAttemptCompletesOnceUnderConcurrency(t *testing.T) {
	f := newAuthFixture(t)
	calls := linkedProvider(t, f)
	cb := f.begin(t, "oidc")

	const n = 8
	statuses := make(chan int, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- f.do(t, http.MethodPost, "/oauth/oidc/callback", cb).status
		}()
	}
	wg.Wait()
	close(statuses)
	ok := 0
	for s := range statuses {
		if s == http.StatusOK {
			ok++
		} else if s != http.StatusUnauthorized {
			t.Fatalf("status %d", s)
		}
	}
	if ok != 1 || calls.count() != 1 {
		t.Fatalf("%d sign-ins and %d code exchanges from one attempt", ok, calls.count())
	}
}

func TestOAuthAttemptResponsesAreNotStored(t *testing.T) {
	f := newAuthFixture(t)
	linkedProvider(t, f)
	u := f.user(t, "owner", "right-password", true)
	f.signedIn(u.ID)
	start, _ := authorizeURL(t, f, consoleCallback)
	link, _ := f.startLink(t, u.ID, map[string]string{"redirect_uri": consoleCallback, "password": "right-password"})
	callback := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
	for step, reply := range map[string]answer{"authorize": start, "link": link, "callback": callback} {
		if reply.status != http.StatusOK || reply.cacheControl != "no-store" {
			t.Errorf("%s should return 200 with Cache-Control: no-store, got status=%d, cache=%q", step, reply.status, reply.cacheControl)
		}
	}
}
