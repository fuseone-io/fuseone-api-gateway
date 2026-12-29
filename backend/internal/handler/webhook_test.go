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
	"github.com/fuseone/api-gateway/internal/testdb"
)

func webhooksRouter(t *testing.T) (*gin.Engine, *pgxpool.Pool, uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user, conn uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers) VALUES('k','{localhost:9092}') RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	ids := make([]uuid.UUID, 2)
	for i, slug := range []string{"orders", "payments"} {
		if err := pool.QueryRow(ctx, `INSERT INTO event_apis(name,slug,kafka_connection_id,topic_name)
 VALUES($1,$1,$2,'events') RETURNING id`, slug, conn).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	h := NewWebhookHandler(repository.NewWebhookRepository(pool),
		middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	r.GET("/event-apis/:id/webhooks/:whId", h.Get)
	r.POST("/event-apis/:id/webhooks", h.Create)
	r.PUT("/event-apis/:id/webhooks/:whId", h.Update)
	r.GET("/event-apis/:id/webhooks/:whId/deliveries", h.ListDeliveries)
	r.POST("/event-apis/:id/webhooks/:whId/deliveries/:dlvId/retry", h.RetryDelivery)
	return r, pool, ids[0], ids[1]
}

type webhookAnswer struct {
	Data struct {
		ID          uuid.UUID         `json:"id"`
		Headers     map[string]string `json:"headers"`
		RetryPolicy struct {
			MaxAttempts    int   `json:"max_attempts"`
			BackoffSeconds []int `json:"backoff_seconds"`
		} `json:"retry_policy"`
		Ordered bool `json:"ordered"`
	} `json:"data"`
}

func decodeWebhook(t *testing.T, body []byte) webhookAnswer {
	t.Helper()
	var a webhookAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return a
}

// A subscription without a policy gets the default; one given is kept
// as sent, and ordered is stored.
func TestWebhookCreateDefaults(t *testing.T) {
	r, _, orders, _ := webhooksRouter(t)
	path := "/event-apis/" + orders.String() + "/webhooks"

	w := credentialsRequest(t, r, "POST", path, gin.H{"url": "https://example.test/a"})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	a := decodeWebhook(t, w.Body.Bytes())
	if a.Data.RetryPolicy.MaxAttempts != 4 || len(a.Data.RetryPolicy.BackoffSeconds) != 3 || a.Data.Ordered {
		t.Fatalf("defaults: %s", w.Body)
	}

	w = credentialsRequest(t, r, "POST", path, gin.H{
		"url": "https://example.test/b", "ordered": true,
		"headers":      gin.H{"Authorization": "Bearer t", "X-Team": "billing"},
		"retry_policy": gin.H{"max_attempts": 2, "backoff_seconds": []int{5}},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	a = decodeWebhook(t, w.Body.Bytes())
	if !a.Data.Ordered || a.Data.RetryPolicy.MaxAttempts != 2 || a.Data.Headers["X-Team"] != "billing" {
		t.Fatalf("stored: %s", w.Body)
	}
	got := credentialsRequest(t, r, "GET", path+"/"+a.Data.ID.String(), nil)
	if g := decodeWebhook(t, got.Body.Bytes()); !g.Data.Ordered || g.Data.RetryPolicy.BackoffSeconds[0] != 5 {
		t.Fatalf("read back: %s", got.Body)
	}
}

// Headers and retry policies the Event Gateway cannot send are refused,
// on create and on update, and so are the headers it sets itself.
func TestWebhookValidation(t *testing.T) {
	r, _, orders, _ := webhooksRouter(t)
	path := "/event-apis/" + orders.String() + "/webhooks"
	w := credentialsRequest(t, r, "POST", path, gin.H{"url": "https://example.test/a"})
	id := decodeWebhook(t, w.Body.Bytes()).Data.ID.String()

	for name, body := range map[string]gin.H{
		"headers not an object":  {"headers": []string{"a"}},
		"header value a number":  {"headers": gin.H{"X-A": 1}},
		"header value null":      {"headers": gin.H{"X-A": nil}},
		"duplicate header":       {"headers": gin.H{"X-Team": "a", "x-team": "b"}},
		"header name with space": {"headers": gin.H{"X A": "1"}},
		"empty header name":      {"headers": gin.H{"": "1"}},
		"line break in value":    {"headers": gin.H{"X-A": "1\r\nX-B: 2"}},
		"signature header":       {"headers": gin.H{"x-webhook-signature-256": "sha256=0"}},
		"delivery id header":     {"headers": gin.H{"X-Delivery-ID": "1"}},
		"content type":           {"headers": gin.H{"Content-Type": "text/plain"}},
		"host":                   {"headers": gin.H{"Host": "other.test"}},
		"too many headers":       {"headers": manyHeaders(33)},
		"long header value":      {"headers": gin.H{"X-A": strings.Repeat("v", 4097)}},
		"policy not an object":   {"retry_policy": 3},
		"no attempts":            {"retry_policy": gin.H{"max_attempts": 0, "backoff_seconds": []int{1}}},
		"too many attempts":      {"retry_policy": gin.H{"max_attempts": 21, "backoff_seconds": []int{1}}},
		"no waits":               {"retry_policy": gin.H{"max_attempts": 2, "backoff_seconds": []int{}}},
		"zero wait":              {"retry_policy": gin.H{"max_attempts": 2, "backoff_seconds": []int{0}}},
		"wait over a day":        {"retry_policy": gin.H{"max_attempts": 2, "backoff_seconds": []int{86401}}},
		"unknown policy field":   {"retry_policy": gin.H{"max_attempts": 2, "backoff_seconds": []int{1}, "jitter": true}},
		"fractional attempts":    {"retry_policy": gin.H{"max_attempts": 2.5, "backoff_seconds": []int{1}}},
	} {
		create := gin.H{"url": "https://example.test/x"}
		for k, v := range body {
			create[k] = v
		}
		if w := credentialsRequest(t, r, "POST", path, create); w.Code != http.StatusBadRequest {
			t.Errorf("create, %s: %d %s", name, w.Code, w.Body)
		}
		if w := credentialsRequest(t, r, "PUT", path+"/"+id, body); w.Code != http.StatusBadRequest {
			t.Errorf("update, %s: %d %s", name, w.Code, w.Body)
		}
	}

	w = credentialsRequest(t, r, "PUT", path+"/"+id, gin.H{"ordered": true, "headers": manyHeaders(32)})
	if w.Code != http.StatusOK || !decodeWebhook(t, w.Body.Bytes()).Data.Ordered {
		t.Fatalf("valid update: %d %s", w.Code, w.Body)
	}
}

func manyHeaders(n int) gin.H {
	h := gin.H{}
	for i := range n {
		h["X-H"+strings.Repeat("a", i)] = "v"
	}
	return h
}

// A subscription is reached through its own Event API only.
func TestWebhookBelongsToItsEventAPI(t *testing.T) {
	r, _, orders, payments := webhooksRouter(t)
	w := credentialsRequest(t, r, "POST", "/event-apis/"+orders.String()+"/webhooks", gin.H{"url": "https://example.test/a"})
	id := decodeWebhook(t, w.Body.Bytes()).Data.ID.String()
	other := "/event-apis/" + payments.String() + "/webhooks/" + id
	if w := credentialsRequest(t, r, "GET", other, nil); w.Code != http.StatusNotFound {
		t.Errorf("get: %d", w.Code)
	}
	if w := credentialsRequest(t, r, "PUT", other, gin.H{"url": "https://example.test/b"}); w.Code != http.StatusNotFound {
		t.Errorf("update: %d", w.Code)
	}
}

// A manual retry sends a delivery that failed or was skipped again, with
// a fresh count of attempts; a pending, delivered or bodiless one cannot be
// retried. The log shows why a delivery was skipped, never its body.
func TestWebhookRetryDelivery(t *testing.T) {
	r, pool, orders, _ := webhooksRouter(t)
	ctx := context.Background()
	base := "/event-apis/" + orders.String() + "/webhooks"
	w := credentialsRequest(t, r, "POST", base, gin.H{"url": "https://example.test/a"})
	sub := decodeWebhook(t, w.Body.Bytes()).Data.ID
	path := base + "/" + sub.String() + "/deliveries"

	insert := func(status string, payload []byte, reason *string) uuid.UUID {
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO webhook_deliveries (subscription_id, event_api_id, kafka_partition, kafka_offset,
			status, attempts, payload, reason, completed_at)
			VALUES ($1, $2, 0, 1, $3, 4, $4, $5, CASE WHEN $3 = 'pending' THEN NULL ELSE now() END) RETURNING id`,
			sub, orders, status, payload, reason).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	circuit := "circuit_open"
	failed := insert("failed", []byte(`{"secret":"body"}`), nil)
	skipped := insert("skipped", []byte(`{}`), &circuit)
	delivered := insert("success", nil, nil)
	pending := insert("pending", []byte(`{}`), nil)
	upgraded := insert("failed", nil, nil)

	list := credentialsRequest(t, r, "GET", path, nil)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"reason":"circuit_open"`) ||
		strings.Contains(list.Body.String(), "secret") || strings.Contains(list.Body.String(), "payload") {
		t.Fatalf("deliveries: %d %s", list.Code, list.Body)
	}

	for _, id := range []uuid.UUID{failed, skipped} {
		if w := credentialsRequest(t, r, "POST", path+"/"+id.String()+"/retry", nil); w.Code != http.StatusOK {
			t.Fatalf("retry: %d %s", w.Code, w.Body)
		}
		var status string
		var attempts int
		var due, open bool
		if err := pool.QueryRow(ctx, `SELECT status, attempts, next_retry_at <= now(), completed_at IS NULL AND reason IS NULL
			FROM webhook_deliveries WHERE id = $1`, id).Scan(&status, &attempts, &due, &open); err != nil {
			t.Fatal(err)
		}
		if status != "pending" || attempts != 0 || !due || !open {
			t.Fatalf("after retry: %s %d due=%v open=%v", status, attempts, due, open)
		}
	}
	for _, id := range []uuid.UUID{delivered, pending, upgraded} {
		if w := credentialsRequest(t, r, "POST", path+"/"+id.String()+"/retry", nil); w.Code != http.StatusConflict {
			t.Errorf("retry: %d %s", w.Code, w.Body)
		}
	}
	if w := credentialsRequest(t, r, "POST", path+"/"+uuid.NewString()+"/retry", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown delivery: %d %s", w.Code, w.Body)
	}
}
