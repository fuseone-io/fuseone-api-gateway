// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// Distinct markers, so a leak names the field.
const (
	saslPassword = "sasl-password-marker"
	natsToken    = "nats-token-marker"
	hookSecret   = "webhook-secret-marker"
	tlsKey       = "tls-key-marker"
)

// A user seed and its .creds file, as NATS connections take them.
var natsSeed, natsCreds = newNATSUser()

var allSecrets = []string{saslPassword, natsToken, natsSeed, natsCreds, hookSecret, tlsKey}

type secretsFixture struct {
	pool   *pgxpool.Pool
	r      *gin.Engine
	sealer *sealing.Sealer
	conns  *repository.KafkaConnectionRepository
}

func newSecretsFixture(t *testing.T) *secretsFixture {
	t.Helper()
	pool, _ := testdb.Pool(t)
	log := zap.NewNop()
	f := &secretsFixture{pool: pool, sealer: sealing.New("event-secrets-test")}
	f.conns = repository.NewKafkaConnectionRepository(pool)
	f.conns.SetSealer(f.sealer)
	hooks := repository.NewWebhookRepository(pool)
	hooks.SetSealer(f.sealer)
	audit := middleware.NewAuditLogger(repository.NewAuditRepository(pool), log)
	kh := NewKafkaHandler(f.conns, audit, log)
	wh := NewWebhookHandler(hooks, audit)
	r := gin.New()
	r.GET("/connections", kh.ListConnections)
	r.GET("/connections/:id", kh.GetConnection)
	r.POST("/connections", kh.CreateConnection)
	r.PUT("/connections/:id", kh.UpdateConnection)
	r.GET("/event-apis/:id/webhooks", wh.List)
	r.POST("/event-apis/:id/webhooks", wh.Create)
	r.GET("/event-apis/:id/webhooks/:whId", wh.Get)
	r.PUT("/event-apis/:id/webhooks/:whId", wh.Update)
	f.r = r
	return f
}

func noSecrets(t *testing.T, what, body string) {
	t.Helper()
	for _, s := range allSecrets {
		if strings.Contains(body, s) {
			t.Fatalf("%s shows %q: %s", what, s, body)
		}
	}
	if strings.Contains(body, sealing.Prefix) {
		t.Fatalf("%s shows a sealed value: %s", what, body)
	}
}

func (f *secretsFixture) call(t *testing.T, method, path string, body any, want int) map[string]any {
	t.Helper()
	w := credentialsRequest(t, f.r, method, path, body)
	if w.Code != want {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	noSecrets(t, method+" "+path, w.Body.String())
	var out struct {
		Data any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: %v", w.Body, err)
	}
	obj, _ := out.Data.(map[string]any) // nil for lists
	return obj
}

func (f *secretsFixture) column(t *testing.T, table, col string, id any) string {
	t.Helper()
	var v *string
	if err := f.pool.QueryRow(context.Background(),
		"SELECT "+col+" FROM "+table+" WHERE id = $1", id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v == nil {
		return ""
	}
	return *v
}

func flags(t *testing.T, got map[string]any, want map[string]bool) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

// Connection credentials are write-only and stored sealed.
func TestConnectionSecretsAreWriteOnlyAndSealed(t *testing.T) {
	f := newSecretsFixture(t)

	kafka := f.call(t, "POST", "/connections", gin.H{
		"name": "k", "brokers": []string{"kafka:9092"}, "security_protocol": "SASL_PLAINTEXT",
		"sasl_mechanism": "PLAIN", "sasl_username": "app", "sasl_password": saslPassword,
	}, http.StatusCreated)
	flags(t, kafka, map[string]bool{"sasl_password_set": true})
	kid := kafka["id"].(string)

	// A NATS connection takes one way to authenticate: one of each.
	nats := map[string]string{}
	for col, want := range map[string]string{"nats_token": natsToken, "nats_nkey_seed": natsSeed, "nats_credentials": natsCreds} {
		conn := f.call(t, "POST", "/connections", gin.H{
			"name": col, "connection_type": "nats", "nats_urls": []string{"nats://n:4222"}, col: want,
		}, http.StatusCreated)
		flags(t, conn, map[string]bool{col + "_set": true})
		id := conn["id"].(string)
		nats[col] = id
		flags(t, f.call(t, "GET", "/connections/"+id, nil, http.StatusOK), map[string]bool{col + "_set": true})

		// Stored sealed, and opened for connecting.
		raw := f.column(t, "kafka_connections", col, id)
		if !sealing.IsSealed(raw) {
			t.Fatalf("%s stored as %q", col, raw)
		}
		if got, err := f.sealer.Open(raw); err != nil || got != want {
			t.Fatalf("%s opens to %q (%v)", col, got, err)
		}
	}
	f.call(t, "GET", "/connections", nil, http.StatusOK)
	nid := nats["nats_token"]
	if raw := f.column(t, "kafka_connections", "sasl_password", kid); !sealing.IsSealed(raw) {
		t.Fatalf("sasl_password stored as %q", raw)
	}
	conn, err := f.conns.Get(context.Background(), uuid.MustParse(kid))
	if err != nil || conn.SASLPassword == nil || *conn.SASLPassword != saslPassword {
		t.Fatalf("opened for connecting: %v %v", conn, err)
	}

	// An update without the fields keeps them; "" clears one.
	flags(t, f.call(t, "PUT", "/connections/"+nid, gin.H{"description": "edited"}, http.StatusOK),
		map[string]bool{"nats_token_set": true})
	if got, _ := f.sealer.Open(f.column(t, "kafka_connections", "nats_token", nid)); got != natsToken {
		t.Fatalf("token after an unrelated edit: %q", got)
	}
	flags(t, f.call(t, "PUT", "/connections/"+nid, gin.H{"nats_token": ""}, http.StatusOK),
		map[string]bool{"nats_token_set": false})
	if raw := f.column(t, "kafka_connections", "nats_token", nid); raw != "" {
		t.Fatalf("cleared token stored as %q", raw)
	}
	flags(t, f.call(t, "PUT", "/connections/"+kid, gin.H{"sasl_username": "other"}, http.StatusOK),
		map[string]bool{"sasl_password_set": true})
	// Stored credentials are opened and checked again on an edit.
	flags(t, f.call(t, "PUT", "/connections/"+nats["nats_credentials"], gin.H{"description": "edited"}, http.StatusOK),
		map[string]bool{"nats_credentials_set": true})
}

// A webhook's signing secret is write-only and stored sealed.
func TestWebhookSecretIsWriteOnlyAndSealed(t *testing.T) {
	f := newSecretsFixture(t)
	var conn, api uuid.UUID
	ctx := context.Background()
	if err := f.pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers) VALUES('k','{k:9092}') RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO event_apis(name,slug,kafka_connection_id,topic_name) VALUES('w','w',$1,'t') RETURNING id`, conn).Scan(&api); err != nil {
		t.Fatal(err)
	}
	base := "/event-apis/" + api.String() + "/webhooks"
	hook := f.call(t, "POST", base, gin.H{"url": "https://hooks.example.com/in", "secret": hookSecret}, http.StatusCreated)
	flags(t, hook, map[string]bool{"secret_set": true})
	id := hook["id"].(string)
	f.call(t, "GET", base, nil, http.StatusOK)
	flags(t, f.call(t, "GET", base+"/"+id, nil, http.StatusOK), map[string]bool{"secret_set": true})

	raw := f.column(t, "webhook_subscriptions", "secret", id)
	if got, err := f.sealer.Open(raw); err != nil || got != hookSecret {
		t.Fatalf("stored %q opens to %q (%v)", raw, got, err)
	}
	flags(t, f.call(t, "PUT", base+"/"+id, gin.H{"description": "edited"}, http.StatusOK), map[string]bool{"secret_set": true})
	if got, _ := f.sealer.Open(f.column(t, "webhook_subscriptions", "secret", id)); got != hookSecret {
		t.Fatalf("secret after an unrelated edit: %q", got)
	}
	flags(t, f.call(t, "PUT", base+"/"+id, gin.H{"secret": ""}, http.StatusOK), map[string]bool{"secret_set": false})

	// Without a secret, nothing to show either.
	plain := f.call(t, "POST", base, gin.H{"url": "https://hooks.example.com/plain"}, http.StatusCreated)
	flags(t, plain, map[string]bool{"secret_set": false})
}

// Rows recorded in clear before sealing are sealed at start, once.
func TestStoredEventSecretsInClearAreSealed(t *testing.T) {
	f := newSecretsFixture(t)
	ctx := context.Background()
	var kid, nid, api, hid uuid.UUID
	if err := f.pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers,security_protocol,sasl_mechanism,sasl_username,sasl_password,tls_client_key)
		VALUES('k','{k:9092}','SASL_SSL','PLAIN','app',$1,$2) RETURNING id`, saslPassword, tlsKey).Scan(&kid); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers,connection_type,nats_urls,nats_token,nats_nkey_seed,nats_credentials)
		VALUES('n','{}','nats','{nats://n:4222}',$1,$2,'') RETURNING id`, natsToken, natsSeed).Scan(&nid); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO event_apis(name,slug,kafka_connection_id,topic_name) VALUES('w','w',$1,'t') RETURNING id`, kid).Scan(&api); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO webhook_subscriptions(event_api_id,url,secret) VALUES($1,'https://h.example.com',$2) RETURNING id`, api, hookSecret).Scan(&hid); err != nil {
		t.Fatal(err)
	}

	n, err := repository.SealStoredEventSecrets(ctx, f.pool, f.sealer)
	if err != nil || n != 3 {
		t.Fatalf("sealed %d rows (%v), want 3", n, err)
	}
	for _, c := range []struct {
		table, col string
		id         uuid.UUID
		want       string
	}{
		{"kafka_connections", "sasl_password", kid, saslPassword},
		{"kafka_connections", "tls_client_key", kid, tlsKey},
		{"kafka_connections", "nats_token", nid, natsToken},
		{"kafka_connections", "nats_nkey_seed", nid, natsSeed},
		{"webhook_subscriptions", "secret", hid, hookSecret},
	} {
		raw := f.column(t, c.table, c.col, c.id)
		if got, err := f.sealer.Open(raw); err != nil || got != c.want {
			t.Errorf("%s.%s: %q opens to %q (%v)", c.table, c.col, raw, got, err)
		}
	}
	// Empty values stay empty, and a second run changes nothing.
	if raw := f.column(t, "kafka_connections", "nats_credentials", nid); raw != "" {
		t.Errorf("empty credentials became %q", raw)
	}
	if n, err := repository.SealStoredEventSecrets(ctx, f.pool, f.sealer); err != nil || n != 0 {
		t.Fatalf("second run sealed %d (%v)", n, err)
	}
}
