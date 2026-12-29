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
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/internal/testpki"
)

func connectionsRouter(t *testing.T) *gin.Engine {
	t.Helper()
	pool, _ := testdb.Pool(t)
	log := zap.NewNop()
	h := NewKafkaHandler(repository.NewKafkaConnectionRepository(pool),
		middleware.NewAuditLogger(repository.NewAuditRepository(pool), log), log)
	r := gin.New()
	r.GET("/connections", h.ListConnections)
	r.GET("/connections/:id", h.GetConnection)
	r.POST("/connections", h.CreateConnection)
	r.PUT("/connections/:id", h.UpdateConnection)
	return r
}

type connBody struct {
	Data map[string]any `json:"data"`
}

func decodeConn(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var b connBody
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return b.Data
}

func TestConnectionTLSSettings(t *testing.T) {
	r := connectionsRouter(t)
	p, other := testpki.New(t, "a"), testpki.New(t, "b")

	w := credentialsRequest(t, r, "POST", "/connections", gin.H{
		"name": "secure", "brokers": []string{"kafka:9093"}, "security_protocol": "SSL",
		"tls_ca_cert": p.CAPEM, "tls_client_cert": p.ClientCertPEM, "tls_client_key": p.ClientKeyPEM,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "PRIVATE KEY") {
		t.Fatalf("the answer shows the client key: %s", w.Body)
	}
	conn := decodeConn(t, w.Body.Bytes())
	id := conn["id"].(string)
	if conn["has_tls_client_key"] != true || conn["tls_ca_cert"] != p.CAPEM || conn["tls_client_cert"] != p.ClientCertPEM {
		t.Fatalf("create answer: %v", conn)
	}

	// Reads never show the key; an update without it keeps it.
	for _, path := range []string{"/connections/" + id, "/connections"} {
		w = credentialsRequest(t, r, "GET", path, nil)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "PRIVATE KEY") || !strings.Contains(w.Body.String(), `"has_tls_client_key":true`) {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
	}
	w = credentialsRequest(t, r, "PUT", "/connections/"+id, gin.H{"description": "kept"})
	if w.Code != http.StatusOK || decodeConn(t, w.Body.Bytes())["has_tls_client_key"] != true {
		t.Fatalf("update without the key: %d %s", w.Code, w.Body)
	}
	// Another certificate needs its own key.
	w = credentialsRequest(t, r, "PUT", "/connections/"+id, gin.H{"tls_client_cert": other.ClientCertPEM})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("certificate with the old key: %d %s", w.Code, w.Body)
	}
	// Empty strings clear the client certificate.
	w = credentialsRequest(t, r, "PUT", "/connections/"+id, gin.H{"tls_client_cert": "", "tls_client_key": ""})
	if w.Code != http.StatusOK || decodeConn(t, w.Body.Bytes())["has_tls_client_key"] != false {
		t.Fatalf("clear the client certificate: %d %s", w.Code, w.Body)
	}

	for name, body := range map[string]gin.H{
		"bad CA":               {"name": "x", "brokers": []string{"k:1"}, "security_protocol": "SSL", "tls_ca_cert": "nope"},
		"cert without key":     {"name": "x", "brokers": []string{"k:1"}, "security_protocol": "SSL", "tls_client_cert": p.ClientCertPEM},
		"mismatched pair":      {"name": "x", "brokers": []string{"k:1"}, "security_protocol": "SSL", "tls_client_cert": p.ClientCertPEM, "tls_client_key": other.ClientKeyPEM},
		"CA on PLAINTEXT":      {"name": "x", "brokers": []string{"k:1"}, "security_protocol": "PLAINTEXT", "tls_ca_cert": p.CAPEM},
		"SASL without secret":  {"name": "x", "brokers": []string{"k:1"}, "security_protocol": "SASL_SSL", "sasl_mechanism": "PLAIN", "sasl_username": "u"},
		"NATS CA without TLS":  {"name": "x", "connection_type": "nats", "nats_urls": []string{"nats://n:4222"}, "tls_ca_cert": p.CAPEM},
		"NATS bad CA with TLS": {"name": "x", "connection_type": "nats", "nats_urls": []string{"nats://n:4222"}, "nats_tls": true, "tls_ca_cert": "nope"},
	} {
		w = credentialsRequest(t, r, "POST", "/connections", body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		} else if strings.Contains(w.Body.String(), "PRIVATE KEY") {
			t.Errorf("%s: the error shows the key", name)
		}
	}

	// The console sends no brokers for NATS.
	for name, body := range map[string]gin.H{
		"NATS without TLS":    {"name": "n0", "connection_type": "nats", "nats_urls": []string{"nats://n:4222"}},
		"NATS tls:// with CA": {"name": "n1", "connection_type": "nats", "nats_urls": []string{"tls://n:4222"}, "tls_ca_cert": p.CAPEM},
		"NATS switch with CA": {"name": "n2", "connection_type": "nats", "nats_urls": []string{"nats://n:4222"}, "nats_tls": true, "tls_ca_cert": p.CAPEM},
	} {
		if w = credentialsRequest(t, r, "POST", "/connections", body); w.Code != http.StatusCreated {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

// Reject settings the selected transport would silently ignore.
func TestConnectionRejectsUnusedSecuritySettings(t *testing.T) {
	r := connectionsRouter(t)
	for name, body := range map[string]gin.H{
		"default protocol":       {"brokers": []string{"k:1"}, "sasl_mechanism": "PLAIN", "sasl_username": "u", "sasl_password": "test-password"},
		"SSL and mechanism":      {"brokers": []string{"k:1"}, "security_protocol": "SSL", "sasl_mechanism": "PLAIN"},
		"plaintext and username": {"brokers": []string{"k:1"}, "security_protocol": "PLAINTEXT", "sasl_username": "u"},
		"SSL and password":       {"brokers": []string{"k:1"}, "security_protocol": "SSL", "sasl_password": "test-password"},
		"Kafka and NATS TLS":     {"brokers": []string{"k:1"}, "nats_tls": true},
		"NATS and Kafka SSL":     {"connection_type": "nats", "nats_urls": []string{"nats://n:4222"}, "security_protocol": "SSL"},
		"NATS and SASL":          {"connection_type": "nats", "nats_urls": []string{"nats://n:4222"}, "sasl_mechanism": "PLAIN"},
	} {
		body["name"] = name
		w := credentialsRequest(t, r, "POST", "/connections", body)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "test-password") {
			t.Errorf("%s: want 400 without credentials, got %d", name, w.Code)
		}
	}
}

func TestConnectionSwitchingOffSASL(t *testing.T) {
	r := connectionsRouter(t)
	w := credentialsRequest(t, r, "POST", "/connections", gin.H{
		"name": "secure", "brokers": []string{"k:1"}, "security_protocol": "SASL_SSL",
		"sasl_mechanism": "PLAIN", "sasl_username": "u", "sasl_password": "test-password",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d", w.Code)
	}
	path := "/connections/" + decodeConn(t, w.Body.Bytes())["id"].(string)
	// A partial edit keeps the current protocol and its credentials.
	w = credentialsRequest(t, r, "PUT", path, gin.H{"description": "edited"})
	if w.Code != http.StatusOK || decodeConn(t, w.Body.Bytes())["sasl_mechanism"] != "PLAIN" {
		t.Fatalf("partial update: %d", w.Code)
	}
	// An explicit conflict must leave the saved connection unchanged.
	w = credentialsRequest(t, r, "PUT", path, gin.H{"security_protocol": "SSL", "sasl_username": "u"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("conflicting update: got %d, want 400", w.Code)
	}
	w = credentialsRequest(t, r, "GET", path, nil)
	if decodeConn(t, w.Body.Bytes())["security_protocol"] != "SASL_SSL" {
		t.Error("conflicting update changed the saved protocol")
	}
	// The console leaves out SASL fields on a real protocol change.
	w = credentialsRequest(t, r, "PUT", path, gin.H{"security_protocol": "SSL"})
	if w.Code != http.StatusOK {
		t.Fatalf("switch to SSL: %d", w.Code)
	}
	w = credentialsRequest(t, r, "GET", path, nil)
	conn := decodeConn(t, w.Body.Bytes())
	if conn["security_protocol"] != "SSL" || conn["sasl_mechanism"] != nil || conn["sasl_username"] != nil || conn["sasl_password"] != nil {
		t.Fatal("switch did not clear stored SASL fields")
	}
	w = credentialsRequest(t, r, "PUT", path, gin.H{"sasl_password": "test-password"})
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "test-password") {
		t.Errorf("password without SASL: got %d, want 400 without credentials", w.Code)
	}
}

// The console's requests carry the signed-in user, as the auth middleware
// sets it: a uuid.UUID. Creating a connection records them as its author.
func TestCreateConnectionRecordsTheSignedInUser(t *testing.T) {
	pool, _ := testdb.Pool(t)
	var admin uuid.UUID
	if err := pool.QueryRow(context.Background(), `SELECT id FROM users WHERE username = 'admin'`).Scan(&admin); err != nil {
		t.Fatal(err)
	}
	log := zap.NewNop()
	h := NewKafkaHandler(repository.NewKafkaConnectionRepository(pool),
		middleware.NewAuditLogger(repository.NewAuditRepository(pool), log), log)
	r := gin.New()
	r.POST("/connections", func(c *gin.Context) { c.Set(string(middleware.UserIDKey), admin) }, h.CreateConnection)

	w := credentialsRequest(t, r, "POST", "/connections", gin.H{
		"name": "orders", "connection_type": "nats", "nats_urls": []string{"nats://nats:4222"},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if got := decodeConn(t, w.Body.Bytes())["created_by"]; got != admin.String() {
		t.Fatalf("created_by = %v, want %s", got, admin)
	}
}
