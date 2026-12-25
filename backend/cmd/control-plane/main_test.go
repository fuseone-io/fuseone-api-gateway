// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/controlplane/pki"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func cli(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(context.Background(), args, &out)
	return out.String(), err
}

func must(t *testing.T, args ...string) string {
	t.Helper()
	out, err := cli(t, args...)
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return out
}

func TestCAInitWritesAPrivateKeyAndRefusesToOverwrite(t *testing.T) {
	dir := t.TempDir()
	must(t, "ca", "init", "--dir", dir)
	for _, f := range []string{"ca.crt", "ca.key"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatal(err)
		}
	}
	info, _ := os.Stat(filepath.Join(dir, "ca.key"))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("ca.key mode %v, want 0600", info.Mode().Perm())
	}
	before, _ := os.ReadFile(filepath.Join(dir, "ca.key"))
	if _, err := cli(t, "ca", "init", "--dir", dir); err == nil {
		t.Fatal("a second ca init succeeded")
	}
	after, _ := os.ReadFile(filepath.Join(dir, "ca.key"))
	if !bytes.Equal(before, after) {
		t.Fatal("the CA key was overwritten")
	}
}

func TestServerCertIsSignedByTheCAForTheHosts(t *testing.T) {
	dir := t.TempDir()
	must(t, "ca", "init", "--dir", dir)
	must(t, "server-cert", "--dir", dir, "--hosts", "cp.example.com,127.0.0.1")
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key"))
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(pair.Certificate[0])
	roots := x509.NewCertPool()
	caPEM, _ := os.ReadFile(filepath.Join(dir, "ca.crt"))
	roots.AppendCertsFromPEM(caPEM)
	for _, host := range []string{"cp.example.com", "127.0.0.1"} {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: host}); err != nil {
			t.Fatalf("%s: %v", host, err)
		}
	}
}

func TestUnknownCommandsAreRefused(t *testing.T) {
	for _, args := range [][]string{nil, {"nope"}, {"ca"}, {"dp", "nope"}} {
		if _, err := cli(t, args...); err == nil {
			t.Fatalf("%v succeeded", args)
		}
	}
}

func TestDataPlanesAreIssuedListedAndRevoked(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	testdb.Env(t, pool, "prod")
	dir, out := t.TempDir(), t.TempDir()
	must(t, "ca", "init", "--dir", dir)

	must(t, "dp", "issue", "--database-url", dsn, "--dir", dir, "--env", "prod", "--name", "edge-1", "--out", out)
	for _, f := range []string{"edge-1.crt", "edge-1.key", "ca.crt"} {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Fatal(err)
		}
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(out, "edge-1.crt"), filepath.Join(out, "edge-1.key"))
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(pair.Certificate[0])
	dps := repository.NewDataPlaneRepository(pool)
	dp, err := dps.BySerial(context.Background(), pki.SerialOf(leaf))
	if err != nil || dp == nil || dp.Name != "edge-1" {
		t.Fatalf("registered data plane: %+v, %v", dp, err)
	}

	if _, err := cli(t, "dp", "issue", "--database-url", dsn, "--dir", dir, "--env", "nope", "--name", "x", "--out", out); err == nil {
		t.Fatal("issued for an unknown environment")
	}

	if list := must(t, "dp", "list", "--database-url", dsn, "--env", "prod"); !strings.Contains(list, "edge-1") {
		t.Fatalf("list:\n%s", list)
	}
	must(t, "dp", "revoke", "--database-url", dsn, "--env", "prod", "--name", "edge-1")
	dp, _ = dps.BySerial(context.Background(), pki.SerialOf(leaf))
	if dp.RevokedAt == nil {
		t.Fatal("not revoked")
	}
	if _, err := cli(t, "dp", "revoke", "--database-url", dsn, "--env", "prod", "--name", "edge-1"); err == nil {
		t.Fatal("revoking nothing succeeded")
	}
}

func TestImportCopiesTheEnvironmentsGatewayConfig(t *testing.T) {
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-KEY") != "k" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		list := []map[string]any{}
		if strings.HasSuffix(r.URL.Path, "/routes") {
			list = append(list, map[string]any{"key": "/apisix/routes/r1", "value": map[string]any{"id": "r1", "uri": "/a"}})
		}
		if strings.HasSuffix(r.URL.Path, "/global_rules") {
			list = append(list, map[string]any{"key": "/apisix/global_rules/1", "value": map[string]any{"id": "1", "plugins": map[string]any{"cors": map[string]any{}}}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total": len(list), "list": list})
	}))
	defer admin.Close()
	pool, dsn := testdb.Pool(t)
	env := testdb.Env(t, pool, "prod")
	if _, err := pool.Exec(context.Background(), `UPDATE environments SET engine = 'apisix', admin_url = $1, api_key = 'k' WHERE id = $2`, admin.URL, env); err != nil {
		t.Fatal(err)
	}

	out := must(t, "import", "--database-url", dsn, "--env", "prod")
	if !strings.Contains(out, "routes") {
		t.Fatalf("output:\n%s", out)
	}
	snap, err := repository.NewGatewayConfigRepository(pool).Snapshot(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(snap.JSON), `"uri": "/a"`) && !strings.Contains(string(snap.JSON), `"uri":"/a"`) {
		t.Fatalf("snapshot: %s", snap.JSON)
	}

	// an environment on fuseone-gw keeps its configuration in Postgres: an
	// import would replace it, so it takes --force
	if _, err := pool.Exec(context.Background(), `UPDATE environments SET engine = 'fuseone-gw' WHERE id = $1`, env); err != nil {
		t.Fatal(err)
	}
	if _, err := cli(t, "import", "--database-url", dsn, "--env", "prod"); err == nil ||
		!strings.Contains(err.Error(), "--force") {
		t.Fatalf("imported over an environment on fuseone-gw: %v", err)
	}
	must(t, "import", "--database-url", dsn, "--env", "prod", "--force")
	// there, global policies are platform flows
	repo := repository.NewGatewayConfigRepository(pool)
	if _, found, _ := repo.Get(context.Background(), env, "global_rules", "1"); found {
		t.Fatal("a global rule imported into an environment on fuseone-gw")
	}
	if _, found, _ := repo.Get(context.Background(), env, "platform_flows", "global-1"); !found {
		t.Fatal("the global rule is not a platform flow")
	}
	// At this point global-1 exists. An identical import must not
	// temporarily publish global_rules/1 alongside platform_flows/global-1.
	before, err := repo.Revision(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	printed := must(t, "import", "--database-url", dsn, "--env", "prod", "--force")
	after, err := repo.Revision(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if after != before || !strings.Contains(printed, fmt.Sprintf("revision %d\n", after)) {
		t.Fatalf("identical import: before=%d, after=%d, output=%s", before, after, printed)
	}
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestServeStreamsTheConfigToAnIssuedDataPlane(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	env := testdb.Env(t, pool, "prod")
	store := repository.NewGatewayConfigRepository(pool)
	ctx := context.Background()
	if _, err := store.Put(ctx, env, "routes", "r1", json.RawMessage(`{"uri":"/one"}`)); err != nil {
		t.Fatal(err)
	}
	sealedKey, _ := sealing.New("config-key").Seal("PRIVATE-KEY")
	if _, err := store.Put(ctx, env, "ssls", "s1",
		json.RawMessage(`{"id":"s1","cert":"CERT","key":"`+sealedKey+`"}`)); err != nil {
		t.Fatal(err)
	}
	dir, out := t.TempDir(), t.TempDir()
	must(t, "ca", "init", "--dir", dir)
	must(t, "server-cert", "--dir", dir, "--hosts", "127.0.0.1")
	must(t, "dp", "issue", "--database-url", dsn, "--dir", dir, "--env", "prod", "--name", "edge-1", "--out", out)

	addr := freeAddr(t)
	sctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		var buf bytes.Buffer
		done <- run(sctx, []string{"serve", "--database-url", dsn, "--dir", dir, "--listen", addr, "--config-key", "config-key"}, &buf)
	}()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("serve did not stop")
		}
	})

	pair, err := tls.LoadX509KeyPair(filepath.Join(out, "edge-1.crt"), filepath.Join(out, "edge-1.key"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	caPEM, _ := os.ReadFile(filepath.Join(out, "ca.crt"))
	roots.AppendCertsFromPEM(caPEM)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{pair}, RootCAs: roots, MinVersion: tls.VersionTLS13,
	})))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	var stream pb.ConfigDiscovery_WatchClient
	var first *pb.ConfigSnapshot
	deadline := time.Now().Add(10 * time.Second)
	for {
		wctx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		stream, err = pb.NewConfigDiscoveryClient(conn).Watch(wctx, &pb.WatchRequest{Version: "test"})
		if err == nil {
			first, err = stream.Recv()
		}
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if first.Environment != "prod" || !strings.Contains(string(first.Config), "/one") {
		t.Fatalf("first snapshot: %s %s", first.Environment, first.Config)
	}
	if !strings.Contains(string(first.Config), `"key":"PRIVATE-KEY"`) {
		t.Fatalf("the certificate key is not opened: %s", first.Config)
	}

	if _, err := store.Put(ctx, env, "routes", "r2", json.RawMessage(`{"uri":"/two"}`)); err != nil {
		t.Fatal(err)
	}
	next, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if next.Revision <= first.Revision || !strings.Contains(string(next.Config), "/two") {
		t.Fatalf("next snapshot: %d %s", next.Revision, next.Config)
	}
}

func TestServeRefusesADatabaseWithoutTheSchema(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	if _, err := pool.Exec(context.Background(), `DROP TABLE data_planes`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	must(t, "ca", "init", "--dir", dir)
	must(t, "server-cert", "--dir", dir, "--hosts", "127.0.0.1")
	_, err := cli(t, "serve", "--database-url", dsn, "--dir", dir, "--listen", freeAddr(t))
	if err == nil || !strings.Contains(err.Error(), "migrat") {
		t.Fatalf("err = %v, want a hint about migrations", err)
	}
}

// A database a migration behind this control plane is refused, naming it:
// the gateway-api of the same version applies it first.
func TestServeRefusesADatabaseAMigrationBehind(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	if _, err := pool.Exec(context.Background(),
		`DELETE FROM schema_migrations WHERE version = '000044_data_plane_applied.up.sql'`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	must(t, "ca", "init", "--dir", dir)
	must(t, "server-cert", "--dir", dir, "--hosts", "127.0.0.1")
	_, err := cli(t, "serve", "--database-url", dsn, "--dir", dir, "--listen", freeAddr(t))
	if err == nil || !strings.Contains(err.Error(), "000044_data_plane_applied") {
		t.Fatalf("err = %v, want the pending migration named", err)
	}
}

func TestImportCommandSealsManagerCredentials(t *testing.T) {
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list := []map[string]any{}
		if strings.HasSuffix(r.URL.Path, "/secrets") {
			list = append(list, map[string]any{
				"key":   "/apisix/secrets/vault/1",
				"value": map[string]any{"id": "vault/1", "uri": "http://v", "prefix": "kv", "token": "fixture-token"},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total": len(list), "list": list})
	}))
	defer admin.Close()
	pool, dsn := testdb.Pool(t)
	env := testdb.Env(t, pool, "prod")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE environments SET admin_url = $1 WHERE id = $2`, admin.URL, env); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewGatewayConfigRepository(pool)
	for _, tc := range []struct {
		name, envKey, flagKey, wantKey string
	}{
		{"environment", "env-fixture", "", "env-fixture"},
		{"flag", "", "flag-fixture", "flag-fixture"},
		{"flag takes precedence", "env-fixture", "flag-fixture", "flag-fixture"},
		{"no key", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GATEWAY_CONFIG_KEY", tc.envKey)
			args := []string{"import", "--database-url", dsn, "--env", "prod"}
			if tc.flagKey != "" {
				args = append(args, "--config-key", tc.flagKey)
			}
			out := must(t, args...)
			warning := strings.Contains(out, "stored in clear")
			if warning != (tc.wantKey == "") {
				t.Fatalf("unexpected plaintext warning state: %v", warning)
			}
			raw, found, err := repo.Get(ctx, env, "secrets", "vault/1")
			if err != nil || !found {
				t.Fatalf("manager missing (found=%v, err=%v)", found, err)
			}
			var stored struct{ Token string }
			if err := json.Unmarshal(raw, &stored); err != nil {
				t.Fatal(err)
			}
			if tc.wantKey == "" {
				if stored.Token != "fixture-token" {
					t.Fatal("unexpected import result without a key")
				}
				return
			}
			if !sealing.IsSealed(stored.Token) {
				t.Fatal("import did not seal the credential")
			}
			opened, err := sealing.New(tc.wantKey).Open(stored.Token)
			if err != nil || opened != "fixture-token" {
				t.Fatal("imported credential did not round-trip with the expected key")
			}
		})
	}
}
