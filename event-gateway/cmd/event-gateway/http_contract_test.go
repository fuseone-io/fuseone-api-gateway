// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

// Exercise the actual router, including errors generated before the
// WebSocket upgrade by the router or the WebSocket library itself.
func TestRouteAndHandshakeErrorsAreJSON(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		method, path string
		status       int
		code         string
	}{
		{"GET", "/topics/open/missing", 404, "not_found"},
		{"GET", "/topics/open/produce", 405, "method_not_allowed"},
		{"GET", "/topics/open/ws", 426, "upgrade_required"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			resp := f.do(t, anonymous, tc.method, tc.path, "")
			if tc.status == 405 && resp.Header.Get("Allow") != "POST" {
				t.Errorf("Allow = %q", resp.Header.Get("Allow"))
			}
			if tc.status == 426 && !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
				t.Errorf("Upgrade = %q", resp.Header.Get("Upgrade"))
			}
			checkHTTPError(t, resp, tc.status, tc.code)
		})
	}
	t.Run("bad handshake", func(t *testing.T) {
		req, err := http.NewRequest("GET", f.srv.URL+"/topics/open/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header = anonymous.header()
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		checkHTTPError(t, resp, 400, "invalid_request")
	})
}

func checkHTTPError(t *testing.T, resp *http.Response, status int, code string) {
	t.Helper()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Error struct{ Code, Message string }
	}
	if resp.StatusCode != status || resp.Header.Get("Content-Type") != "application/json" || json.Unmarshal(data, &reply) != nil || reply.Error.Code != code || reply.Error.Message == "" {
		t.Fatalf("want %d %s, got %d %q %q", status, code, resp.StatusCode, resp.Header.Get("Content-Type"), data)
	}
}

// The gateway must not accept a publish as JSON and then return its
// bytes as base64. Native broker clients can still write binary values.
func TestRESTProduceRejectsInvalidUTF8(t *testing.T) {
	f := newFixture(t)
	resp := f.do(t, anonymous, "POST", "/topics/open/produce", `{"value":"`+"\xff"+`"}`)
	if f.provider.count() != 0 {
		t.Error("published invalid UTF-8")
	}
	checkHTTPError(t, resp, 400, "invalid_request")
}

func TestWebSocketPublishRejectsInvalidUTF8(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.srv.URL, "http")+"/topics/open/ws?mode=publish", &websocket.DialOptions{HTTPHeader: anonymous.header()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if _, _, err := c.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"action":"publish","value":"`+"\xff"+`"}`)); err != nil {
		t.Fatal(err)
	}
	_, data, err := c.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusInvalidFramePayloadData || f.provider.count() != 0 {
		t.Fatalf("want close 1007 before publishing, got %s %v (published %d)", data, err, f.provider.count())
	}
}
