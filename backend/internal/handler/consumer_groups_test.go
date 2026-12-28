// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const egToken = "tttttttttttttttttttttttttttttttt"

type egCall struct {
	method, rawPath, query, auth, body string
}

// fakeEventGateway records the calls and answers with status.
func fakeEventGateway(t *testing.T, status int) (*httptest.Server, *[]egCall) {
	t.Helper()
	var calls []egCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, egCall{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("Authorization"), string(b)})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"groups":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func groupsRouter(egURL, token string) *gin.Engine {
	h := NewConsumerGroupsHandler(egURL, token, zap.NewNop())
	r := gin.New()
	r.GET("/event-apis/:id/consumer-groups", h.List)
	r.GET("/event-apis/:id/consumer-groups/:groupId", h.Describe)
	r.POST("/event-apis/:id/consumer-groups/:groupId/reset", h.ResetOffsets)
	return r
}

func serve(r *gin.Engine, method, target, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader(body)))
	return w
}

func TestConsumerGroupsProxySendsTheToken(t *testing.T) {
	eg, calls := fakeEventGateway(t, http.StatusOK)
	r := groupsRouter(eg.URL, egToken)
	id := uuid.New().String()

	for _, tc := range []struct{ method, target, body, wantPath string }{
		{"GET", "/event-apis/" + id + "/consumer-groups", "", "/internal/event-apis/" + id + "/consumer-groups"},
		{"GET", "/event-apis/" + id + "/consumer-groups/fuseone-eg-sse-a", "", "/internal/event-apis/" + id + "/consumer-groups/fuseone-eg-sse-a"},
		{"POST", "/event-apis/" + id + "/consumer-groups/g1/reset", `{"strategy":"earliest"}`, "/internal/event-apis/" + id + "/consumer-groups/g1/reset"},
	} {
		*calls = nil
		w := serve(r, tc.method, tc.target, tc.body)
		if w.Code != http.StatusOK || len(*calls) != 1 {
			t.Fatalf("%s %s: %d, %d calls", tc.method, tc.target, w.Code, len(*calls))
		}
		got := (*calls)[0]
		if got.auth != "Bearer "+egToken || got.rawPath != tc.wantPath || got.method != tc.method || got.body != tc.body {
			t.Errorf("%s %s: sent %+v", tc.method, tc.target, got)
		}
	}
}

// A group id is one path segment on the Event Gateway, whatever it holds.
func TestConsumerGroupsProxyEscapesTheGroup(t *testing.T) {
	eg, calls := fakeEventGateway(t, http.StatusOK)
	r := groupsRouter(eg.URL, egToken)
	id := uuid.New().String()

	for group, want := range map[string]string{
		"a%3Fstrategy=x%23f": "a%3Fstrategy=x%23f",
		"..":                 "%2E%2E",
		"a%20b":              "a%20b",
	} {
		*calls = nil
		w := serve(r, "GET", "/event-apis/"+id+"/consumer-groups/"+group, "")
		if w.Code != http.StatusOK || len(*calls) != 1 {
			t.Fatalf("%s: %d, %d calls", group, w.Code, len(*calls))
		}
		got := (*calls)[0]
		if wantPath := "/internal/event-apis/" + id + "/consumer-groups/" + want; got.rawPath != wantPath || got.query != "" {
			t.Errorf("%s: sent path %q query %q, want %q", group, got.rawPath, got.query, wantPath)
		}
	}
}

func TestConsumerGroupsProxyRefusesABadID(t *testing.T) {
	eg, calls := fakeEventGateway(t, http.StatusOK)
	r := groupsRouter(eg.URL, egToken)
	for _, target := range []string{"/event-apis/not-a-uuid/consumer-groups", "/event-apis/" + uuid.New().String() + "%3Fx/consumer-groups"} {
		if w := serve(r, "GET", target, ""); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", target, w.Code)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("%d calls reached the Event Gateway", len(*calls))
	}
}

// The Event Gateway refusing the backend is a server-side problem: the
// console must not read it as its own session ending.
func TestConsumerGroupsProxyWhenTheTokenIsRefused(t *testing.T) {
	eg, _ := fakeEventGateway(t, http.StatusUnauthorized)
	for _, token := range []string{egToken, ""} {
		w := serve(groupsRouter(eg.URL, token), "GET", "/event-apis/"+uuid.New().String()+"/consumer-groups", "")
		if w.Code != http.StatusBadGateway {
			t.Errorf("token %q: %d, want 502", token, w.Code)
		}
		if !strings.Contains(w.Body.String(), "FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN") || strings.Contains(w.Body.String(), egToken) {
			t.Errorf("token %q: %s", token, w.Body)
		}
	}
}
