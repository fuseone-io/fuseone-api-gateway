// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// whileHeld runs hold in a transaction, sends call meanwhile, waits until
// call waits for a lock the transaction holds, commits, and returns call's
// answer: call is ordered after the change, as a concurrent request would be.
func (p *tokenAPI) whileHeld(hold func(pgx.Tx), call func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	p.t.Helper()
	ctx := context.Background()
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		p.t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op once committed
	hold(tx)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- call() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			p.t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case w := <-done:
			p.t.Fatalf("the request did not wait for the change: %d %s", w.Code, w.Body)
		default:
		}
		if time.Now().After(deadline) {
			p.t.Fatal("the request never waited")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		p.t.Fatal(err)
	}
	return <-done
}

func (p *tokenAPI) exec1(tx pgx.Tx, sql string, args ...any) {
	p.t.Helper()
	if _, err := tx.Exec(context.Background(), sql, args...); err != nil {
		p.t.Fatal(err)
	}
}

func (p *tokenAPI) tokensOf(account uuid.UUID) int {
	p.t.Helper()
	var n int
	if err := p.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM api_tokens WHERE owner_id = $1`, account).Scan(&n); err != nil {
		p.t.Fatal(err)
	}
	return n
}

// An issuance that meets a concurrent change acts on the change: the
// grantor's role, the account's role, a suspension and a retirement.
func TestServiceAccountIssuanceWaitsForConcurrentChanges(t *testing.T) {
	p := newServiceAccountAPI(t)
	issuer, session := p.manager("ana", managerPerms...)
	role := p.role("routes:read")
	narrow := p.role()
	issue := func(account uuid.UUID) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder {
			return p.do("POST", "/api/service-accounts/"+account.String()+"/tokens", session, request([]string{"routes:read"}, 30))
		}
	}

	grantorLoses := p.createAccount(session, "grantor-loses", role)
	w := p.whileHeld(func(tx pgx.Tx) {
		p.exec1(tx, `UPDATE roles SET permissions = '["routes:read","service_accounts:read"]'
			WHERE id = (SELECT role_id FROM users WHERE id = $1)`, issuer)
	}, issue(grantorLoses.ID))
	p.want("issuance after the grantor lost the permission", w, 403)
	p.exec(`UPDATE roles SET permissions = $1 WHERE id = (SELECT role_id FROM users WHERE id = $2)`, managerPerms, issuer)

	roleChanges := p.createAccount(session, "role-changes", role)
	w = p.whileHeld(func(tx pgx.Tx) {
		p.exec1(tx, `UPDATE users SET role_id = $2 WHERE id = $1`, roleChanges.ID, narrow)
	}, issue(roleChanges.ID))
	p.want("issuance after the account's role narrowed", w, 403)

	suspended := p.createAccount(session, "suspended", role)
	w = p.whileHeld(func(tx pgx.Tx) {
		p.exec1(tx, `UPDATE users SET is_active = FALSE WHERE id = $1`, suspended.ID)
	}, issue(suspended.ID))
	if w.Code != 409 || errorCode(t, w) != "SERVICE_ACCOUNT_SUSPENDED" {
		t.Errorf("issuance after a suspension: %d %s", w.Code, w.Body)
	}

	retired := p.createAccount(session, "retired", role)
	w = p.whileHeld(func(tx pgx.Tx) {
		p.exec1(tx, `UPDATE users SET is_active = FALSE, retired_at = NOW() WHERE id = $1`, retired.ID)
	}, issue(retired.ID))
	if w.Code != 409 || errorCode(t, w) != "SERVICE_ACCOUNT_RETIRED" {
		t.Errorf("issuance after a retirement: %d %s", w.Code, w.Body)
	}
	for _, id := range []uuid.UUID{grantorLoses.ID, roleChanges.ID, suspended.ID, retired.ID} {
		if n := p.tokensOf(id); n != 0 {
			t.Errorf("%s: %d tokens issued against the change", id, n)
		}
	}
}

// A retirement that meets an issuance in flight waits for it and sees its
// token: no credential is left behind a retired account.
func TestServiceAccountRetirementWaitsForAnIssuance(t *testing.T) {
	p := newServiceAccountAPI(t)
	issuer, session := p.manager("ana", managerPerms...)
	sa := p.createAccount(session, "ci", p.role("routes:read"))
	w := p.whileHeld(func(tx pgx.Tx) {
		// what an issuance holds until it commits
		p.exec1(tx, `SELECT 1 FROM users WHERE id = $1 FOR SHARE`, sa.ID)
		p.exec1(tx, `INSERT INTO api_tokens (name, owner_id, created_by, token_hash, prefix, permissions, expires_at)
			VALUES ('in-flight', $1, $2, $3, 'fogw_x', '["routes:read"]', NOW() + interval '1 day')`,
			sa.ID, issuer, uuid.NewString()[:32]+uuid.NewString()[:32])
	}, func() *httptest.ResponseRecorder {
		return p.do("DELETE", "/api/service-accounts/"+sa.ID.String(), session, nil)
	})
	if w.Code != 409 || errorCode(t, w) != "TOKENS_ACTIVE" {
		t.Errorf("retirement during an issuance: %d %s", w.Code, w.Body)
	}
	var retired bool
	if err := p.pool.QueryRow(context.Background(), `SELECT retired_at IS NOT NULL FROM users WHERE id = $1`, sa.ID).Scan(&retired); err != nil || retired {
		t.Errorf("retired %v %v", retired, err)
	}
}
