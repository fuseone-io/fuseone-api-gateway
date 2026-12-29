// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"

	"nhooyr.io/websocket"

	egmw "github.com/fuseone/event-gateway/internal/middleware"
)

// websocket.Accept writes plain text on a rejected handshake. Keep its
// protocol headers and status, and let the gateway format the error.
// A successful 101 must reach the underlying writer before Hijack.
type handshakeWriter struct {
	http.ResponseWriter
	status int
}

func (w *handshakeWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	if status < 400 {
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *handshakeWriter) Write(b []byte) (int, error) {
	if w.status >= 400 {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

// The caller already checked the origin against the Event API's list.
func acceptWebSocket(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	hw := &handshakeWriter{ResponseWriter: w}
	var writer http.ResponseWriter = hw
	if hj, ok := w.(http.Hijacker); ok {
		writer = struct {
			*handshakeWriter
			http.Hijacker
		}{hw, hj}
	}
	conn, err := websocket.Accept(writer, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil && hw.status >= 400 {
		egmw.WriteError(w, hw.status, err.Error())
	}
	return conn, err
}
