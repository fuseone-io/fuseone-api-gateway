// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/fuseone/api-gateway/internal/apiv1"
	"github.com/fuseone/api-gateway/internal/model"
)

// A failure of the server tells the client no more than that, whatever the
// handler wrote; the detail goes to the log. A refusal is left as it is.
func TestServerFailuresSayNoMore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	core, logs := observer.New(zap.ErrorLevel)
	r := gin.New()
	r.Use(apiv1.HideServerErrors(zap.New(core)))
	r.GET("/db", func(c *gin.Context) {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", `pq: relation "secrets" at 10.0.0.5`))
	})
	r.GET("/store", func(c *gin.Context) {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("APISIX_ERROR", "executing request: dial tcp 10.0.0.5:9180"))
	})
	r.GET("/raw", func(c *gin.Context) {
		c.Status(http.StatusServiceUnavailable)
		_, _ = c.Writer.WriteString("upstream detail")
	})
	r.GET("/refused", func(c *gin.Context) {
		c.JSON(http.StatusConflict, model.NewErrorResponse("CONFLICT", "name taken"))
	})
	r.GET("/fine", func(c *gin.Context) { c.JSON(http.StatusOK, model.NewDataResponse("ok")) })

	for path, want := range map[string]struct {
		status int
		code   string
	}{
		"/db":    {500, "INTERNAL"},
		"/store": {502, "GATEWAY_UNAVAILABLE"},
		"/raw":   {503, "UNAVAILABLE"},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		var body model.ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v: %s", path, err, w.Body)
		}
		if w.Code != want.status || body.Error.Code != want.code || strings.Contains(w.Body.String(), "10.0.0.5") ||
			strings.Contains(w.Body.String(), "detail") || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			t.Errorf("%s: %d %q %s", path, w.Code, w.Header().Get("Content-Type"), w.Body)
		}
	}
	if logs.Len() != 3 {
		t.Errorf("logged %v", logs.All())
	}
	for _, l := range logs.All() {
		if r, _ := l.ContextMap()["response"].(string); !strings.Contains(r, "10.0.0.5") && r != "upstream detail" {
			t.Errorf("logged without the detail: %v", l.ContextMap())
		}
	}
	for path, status := range map[string]int{"/refused": 409, "/fine": 200} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status || (status == 409 && !strings.Contains(w.Body.String(), "name taken")) {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

// A handler that panics is a failure of the server too: the client reads
// a 500 and no more, as gin.Recovery around the API logs the panic.
func TestAPanicSaysNoMore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	core, logs := observer.New(zap.ErrorLevel)
	r := gin.New()
	r.Use(gin.RecoveryWithWriter(io.Discard), apiv1.HideServerErrors(zap.New(core)))
	r.GET("/panic", func(c *gin.Context) { panic("secret at 10.0.0.5") })
	r.GET("/fails-then-panics", func(c *gin.Context) {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", "pq: 10.0.0.5"))
		panic("after the answer")
	})
	for _, path := range []string{"/panic", "/fails-then-panics"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		var body model.ErrorResponse
		if w.Code != 500 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error.Code != "INTERNAL" ||
			strings.Contains(w.Body.String(), "10.0.0.5") {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	if logs.Len() != 2 {
		t.Errorf("logged %v", logs.All())
	}
}
