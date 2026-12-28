// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// EventGatewayTokenEnv names the token the backend sends to the Event
// Gateway's operational endpoints; the Event Gateway reads the same variable.
const EventGatewayTokenEnv = "FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN"

// ErrEventGatewayToken is the message for an answer that refused the token.
const ErrEventGatewayToken = "the Event Gateway refused the backend's token: set the same " +
	EventGatewayTokenEnv + " on both"

// NewEventGatewayRequest builds a request to one of the Event Gateway's
// operational endpoints, /internal/<segments...>, with the backend's token.
// Each segment is escaped as one path segment, so a value cannot change
// the path or add a query.
func NewEventGatewayRequest(ctx context.Context, method, baseURL, token string, body io.Reader, segments ...string) (*http.Request, error) {
	escaped := make([]string, len(segments))
	for i, s := range segments {
		escaped[i] = escapeSegment(s)
	}
	target := strings.TrimRight(baseURL, "/") + "/internal/" + strings.Join(escaped, "/")
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, nil
}

func escapeSegment(s string) string {
	switch s {
	case ".", "..":
		return strings.Repeat("%2E", len(s))
	}
	return url.PathEscape(s)
}
