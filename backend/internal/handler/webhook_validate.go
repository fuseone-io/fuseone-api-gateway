// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const (
	maxWebhookHeaders     = 32
	maxWebhookHeaderName  = 256
	maxWebhookHeaderValue = 4096
	maxWebhookAttempts    = 20
	maxWebhookWaits       = 20
	maxWebhookWaitSeconds = 86400
)

// The Event Gateway sets these on every delivery; HTTP sets the others.
var reservedWebhookHeaders = map[string]bool{
	"Content-Type":            true,
	"Content-Length":          true,
	"User-Agent":              true,
	"X-Delivery-Id":           true,
	"X-Event-Api-Id":          true,
	"X-Webhook-Signature-256": true,
	"Host":                    true,
	"Connection":              true,
	"Transfer-Encoding":       true,
	"Te":                      true,
	"Trailer":                 true,
	"Upgrade":                 true,
	"Keep-Alive":              true,
	"Proxy-Connection":        true,
}

// validWebhookHeaders checks the headers a subscription adds to each
// delivery: an object of names to values the Event Gateway can send.
func validWebhookHeaders(raw json.RawMessage) error {
	var headers map[string]*string
	if err := strictJSON(raw, &headers); err != nil || headers == nil {
		return errors.New("headers must be an object of header names to string values")
	}
	if len(headers) > maxWebhookHeaders {
		return fmt.Errorf("at most %d headers", maxWebhookHeaders)
	}
	seen := make(map[string]bool, len(headers))
	for name, value := range headers {
		canonical := http.CanonicalHeaderKey(name)
		switch {
		case !validHeaderName(name) || len(name) > maxWebhookHeaderName:
			return fmt.Errorf("header %q: not a valid header name", name)
		case reservedWebhookHeaders[canonical] || strings.HasPrefix(canonical, "Proxy-"):
			return fmt.Errorf("header %q is set by the gateway", name)
		case seen[canonical]:
			return fmt.Errorf("header %q appears more than once", name)
		case value == nil:
			return fmt.Errorf("header %q must have a string value", name)
		case !validHeaderValue(*value) || len(*value) > maxWebhookHeaderValue:
			return fmt.Errorf("header %q: the value must be at most %d characters, without line breaks or control characters", name, maxWebhookHeaderValue)
		}
		seen[canonical] = true
	}
	return nil
}

// validRetryPolicy checks a subscription's retry policy.
func validRetryPolicy(raw json.RawMessage) error {
	var p struct {
		MaxAttempts    *int  `json:"max_attempts"`
		BackoffSeconds []int `json:"backoff_seconds"`
	}
	if err := strictJSON(raw, &p); err != nil || p.MaxAttempts == nil {
		return errors.New(`retry_policy must be {"max_attempts": N, "backoff_seconds": [seconds, ...]}`)
	}
	if *p.MaxAttempts < 1 || *p.MaxAttempts > maxWebhookAttempts {
		return fmt.Errorf("max_attempts must be between 1 and %d", maxWebhookAttempts)
	}
	if len(p.BackoffSeconds) < 1 || len(p.BackoffSeconds) > maxWebhookWaits {
		return fmt.Errorf("backoff_seconds must have between 1 and %d waits", maxWebhookWaits)
	}
	for _, s := range p.BackoffSeconds {
		if s < 1 || s > maxWebhookWaitSeconds {
			return fmt.Errorf("each wait must be between 1 and %d seconds", maxWebhookWaitSeconds)
		}
	}
	return nil
}

// strictJSON decodes one JSON value without unknown fields.
func strictJSON(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

// validHeaderName: an RFC 9110 token.
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
		if !ok {
			return false
		}
	}
	return true
}

// validHeaderValue: no control characters but tab, and no surrounding
// whitespace, which HTTP would drop.
func validHeaderValue(value string) bool {
	if strings.TrimSpace(value) != value {
		return false
	}
	for i := 0; i < len(value); i++ {
		if c := value[i]; c < ' ' && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}
