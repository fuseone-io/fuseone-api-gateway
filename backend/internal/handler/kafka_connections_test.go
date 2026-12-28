// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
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

// Protocols without SASL keep no SASL settings.
func TestConnectionWithoutSASLDropsSASLFields(t *testing.T) {
	r := connectionsRouter(t)
	w := credentialsRequest(t, r, "POST", "/connections", gin.H{
		"name": "plain", "brokers": []string{"k:1"}, "security_protocol": "PLAINTEXT",
		"sasl_mechanism": "PLAIN", "sasl_username": "u", "sasl_password": "s3cr3t-pw",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	conn := decodeConn(t, w.Body.Bytes())
	if conn["sasl_mechanism"] != nil || conn["sasl_username"] != nil || strings.Contains(w.Body.String(), "s3cr3t-pw") {
		t.Fatalf("SASL kept on PLAINTEXT: %s", w.Body)
	}
}
