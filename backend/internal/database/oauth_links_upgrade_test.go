// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"testing"

	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

func TestOAuthDowngradeKeepsLinks(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	exec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	migration := func(name string) string {
		t.Helper()
		file, err := migrations.FS.ReadFile(name + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		return string(file)
	}
	exec(`INSERT INTO oauth_providers (provider, display_name, client_id, client_secret, is_enabled) VALUES ('oidc','Example','client','secret',true);
       INSERT INTO user_oauth_links(user_id,provider,provider_uid,provider_id,identity_source)
       SELECT u.id, p.provider, 'same-subject',p.id, v.source FROM users u
       CROSS JOIN oauth_providers p CROSS JOIN (VALUES ('source-one'),('source-two')) AS v(source)
       WHERE u.username='admin' AND p.provider='oidc'`)
	down := migration("000065_oauth_link_identity.down")
	if _, err := pool.Exec(ctx, down); err == nil {
		t.Fatal("downgrade silently dropped a link")
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM user_oauth_links WHERE identity_source IS NOT NULL").Scan(&n); err != nil || n != 2 {
		t.Fatalf("expected both original links after refused downgrade: count=%d err=%v", n, err)
	}
	// Model the operator resolving the conflict in this disposable database.
	exec("DELETE FROM user_oauth_links WHERE identity_source='source-two'")
	exec(down)
	exec(migration("000064_oauth_login_attempts.down"))
	exec(migration("000064_oauth_login_attempts.up"))
	exec(migration("000065_oauth_link_identity.up"))
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM user_oauth_links WHERE provider_id IS NULL AND identity_source IS NULL").Scan(&n); err != nil || n != 1 {
		t.Fatalf("missing untrusted historical link on re-upgrade: count=%d err=%v", n, err)
	}
}
