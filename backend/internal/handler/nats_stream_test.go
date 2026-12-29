// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// A JetStream connection stores the settings of the streams the Event
// Gateway creates; values JetStream would refuse are refused here.
func TestNATSStreamSettings(t *testing.T) {
	r := connectionsRouter(t)
	nats := func(extra gin.H) gin.H {
		body := gin.H{"name": "n", "connection_type": "nats", "nats_urls": []string{"nats://n:4222"}, "nats_jetstream": true}
		for k, v := range extra {
			body[k] = v
		}
		return body
	}
	settings := gin.H{"retention": "interest", "storage": "memory", "replicas": 3, "max_age_seconds": 86400}

	w := credentialsRequest(t, r, "POST", "/connections", nats(gin.H{"nats_stream": settings}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	created := decodeConn(t, w.Body.Bytes())
	id := created["id"].(string)
	got := decodeConn(t, credentialsRequest(t, r, "GET", "/connections/"+id, nil).Body.Bytes())
	s, ok := got["nats_stream"].(map[string]any)
	if !ok || s["retention"] != "interest" || s["storage"] != "memory" || s["replicas"] != float64(3) || s["max_age_seconds"] != float64(86400) {
		t.Fatalf("stored settings: %v", got["nats_stream"])
	}

	// Omitted keeps them; null clears them.
	if w := credentialsRequest(t, r, "PUT", "/connections/"+id, gin.H{"name": "n2"}); w.Code != http.StatusOK || decodeConn(t, w.Body.Bytes())["nats_stream"] == nil {
		t.Fatalf("edit without settings: %d %s", w.Code, w.Body)
	}
	if w := credentialsRequest(t, r, "PUT", "/connections/"+id, gin.H{"nats_stream": nil}); w.Code != http.StatusOK || decodeConn(t, w.Body.Bytes())["nats_stream"] != nil {
		t.Fatalf("clear: %d %s", w.Code, w.Body)
	}

	for name, body := range map[string]gin.H{
		"work queue":      nats(gin.H{"nats_stream": gin.H{"retention": "workqueue"}}),
		"unknown storage": nats(gin.H{"nats_stream": gin.H{"storage": "disk"}}),
		"no replicas":     nats(gin.H{"nats_stream": gin.H{"replicas": 0}}),
		"six replicas":    nats(gin.H{"nats_stream": gin.H{"replicas": 6}}),
		"negative age":    nats(gin.H{"nats_stream": gin.H{"max_age_seconds": -1}}),
		"unknown field":   nats(gin.H{"nats_stream": gin.H{"max_bytes": 10}}),
		"core NATS":       nats(gin.H{"nats_jetstream": false, "nats_stream": settings}),
		"Kafka":           {"name": "k", "brokers": []string{"k:9092"}, "nats_stream": settings},
	} {
		if w := credentialsRequest(t, r, "POST", "/connections", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// Turning JetStream off drops the settings with it.
	w = credentialsRequest(t, r, "POST", "/connections", nats(gin.H{"nats_stream": settings}))
	id = decodeConn(t, w.Body.Bytes())["id"].(string)
	if w := credentialsRequest(t, r, "PUT", "/connections/"+id, gin.H{"nats_jetstream": false}); w.Code != http.StatusOK || decodeConn(t, w.Body.Bytes())["nats_stream"] != nil {
		t.Fatalf("JetStream off: %d %s", w.Code, w.Body)
	}
	// Defaults fill what is left out.
	w = credentialsRequest(t, r, "POST", "/connections", nats(gin.H{"nats_stream": gin.H{"max_age_seconds": 0}}))
	if s, _ := decodeConn(t, w.Body.Bytes())["nats_stream"].(map[string]any); w.Code != http.StatusCreated ||
		s["retention"] != "limits" || s["storage"] != "file" || s["replicas"] != float64(1) || s["max_age_seconds"] != float64(0) {
		t.Fatalf("defaults: %d %s", w.Code, w.Body)
	}
}

// An Event API on NATS names a valid subject; one with wildcards can be
// read, from an existing stream, but not produced to.
func TestEventAPINATSSubjects(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user, nats, kafka uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers,connection_type,nats_urls)
		VALUES('n','{}','nats','{nats://n:4222}') RETURNING id`).Scan(&nats); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers) VALUES('k','{k:9092}') RETURNING id`).Scan(&kafka); err != nil {
		t.Fatal(err)
	}
	log := zap.NewNop()
	repo := repository.NewEventApiRepository(pool)
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), log)
	reg.SetStore(repository.NewGatewayConfigRepository(pool))
	h := NewEventApiHandler(repo, service.NewEventApiDeployer(repo, repository.NewApiDeploymentRepository(pool), reg, "", log), middleware.NewAuditLogger(repository.NewAuditRepository(pool), log))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	r.POST("/events", h.Create)
	r.PUT("/events/:id", h.Update)

	n := 0
	create := func(conn uuid.UUID, topic string, produce bool) *httptest.ResponseRecorder {
		n++
		return credentialsRequest(t, r, "POST", "/events", gin.H{
			"name": topic, "slug": fmt.Sprintf("e%d", n), "kafka_connection_id": conn, "topic_name": topic, "rest_produce": produce,
		})
	}
	for _, topic := range []string{"orders", "orders.created", "orders.*", "orders.>", "orders.*.eu"} {
		if w := create(nats, topic, !strings.ContainsAny(topic, "*>")); w.Code != http.StatusCreated {
			t.Errorf("%q: %d %s", topic, w.Code, w.Body)
		}
	}
	for _, topic := range []string{"orders..created", ".orders", "orders.", "orders created", "orders.>.eu", "ord*rs", "orders.>x"} {
		if w := create(nats, topic, false); w.Code != http.StatusBadRequest {
			t.Errorf("%q: %d %s", topic, w.Code, w.Body)
		}
	}
	if w := create(nats, "orders.*", true); w.Code != http.StatusBadRequest {
		t.Errorf("produce to a wildcard: %d %s", w.Code, w.Body)
	}
	// Kafka topics are not NATS subjects.
	if w := create(kafka, "orders.created", true); w.Code != http.StatusCreated {
		t.Errorf("kafka: %d %s", w.Code, w.Body)
	}

	// An edit is checked against the result.
	w := create(nats, "orders.>", false)
	var body struct {
		Data struct{ ID uuid.UUID } `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if w := credentialsRequest(t, r, "PUT", "/events/"+body.Data.ID.String(), gin.H{"rest_produce": true}); w.Code != http.StatusBadRequest {
		t.Errorf("turn produce on for a wildcard: %d %s", w.Code, w.Body)
	}
	// Before validation, wildcard subjects could have REST produce on.
	// The console resends these fields even when only the description changes.
	if _, err := pool.Exec(ctx, "UPDATE event_apis SET rest_produce=true WHERE id=$1", body.Data.ID); err != nil {
		t.Fatal(err)
	}
	edit := gin.H{"description": "updated", "kafka_connection_id": nats, "topic_name": "orders.>", "rest_produce": true}
	if w := credentialsRequest(t, r, "PUT", "/events/"+body.Data.ID.String(), edit); w.Code != http.StatusOK {
		t.Errorf("resend unchanged legacy settings: %d %s", w.Code, w.Body)
	}
	edit["topic_name"] = "orders.*"
	if w := credentialsRequest(t, r, "PUT", "/events/"+body.Data.ID.String(), edit); w.Code != http.StatusBadRequest {
		t.Errorf("switch to another wildcard with produce enabled: %d %s", w.Code, w.Body)
	}
	if w := credentialsRequest(t, r, "PUT", "/events/"+body.Data.ID.String(), gin.H{"topic_name": "orders.new", "rest_produce": true}); w.Code != http.StatusOK {
		t.Errorf("plain subject: %d %s", w.Code, w.Body)
	}
}

func TestNATSStreamAgeFitsDuration(t *testing.T) {
	if _, err := parseNATSStream(json.RawMessage(`{"max_age_seconds":9223372036}`)); err != nil {
		t.Error(err)
	}
	for _, raw := range []string{`{"max_age_seconds":9223372037}`, `{"max_age_seconds":18446744074}`} {
		if _, err := parseNATSStream(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted %s, which overflows a duration", raw)
		}
	}
}
