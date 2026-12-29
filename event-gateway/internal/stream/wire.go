// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"encoding/base64"
	"encoding/json"
	"time"
	"unicode/utf8"
)

// WireMessage is a message as every HTTP protocol carries it: SSE,
// WebSocket, REST consume and webhooks.
type WireMessage struct {
	Key string `json:"key"`
	// Value is the message's JSON, or a base64 string when it is not
	// JSON (Encoding "base64"), or null when there is none.
	Value     json.RawMessage   `json:"value"`
	Encoding  string            `json:"encoding,omitempty"`
	Partition int32             `json:"partition"`
	Offset    int64             `json:"offset"`
	Timestamp string            `json:"timestamp"`
	Headers   map[string]string `json:"headers,omitempty"`
}

// EncodingBase64 marks a value sent in base64.
const EncodingBase64 = "base64"

var jsonNull = json.RawMessage("null")

// Wire is the message as the HTTP protocols carry it.
func (m Message) Wire() WireMessage {
	w := WireMessage{
		Key:       string(m.Key),
		Partition: m.Partition,
		Offset:    m.Offset,
		Timestamp: FormatTime(m.Timestamp),
	}
	if len(m.Headers) > 0 {
		w.Headers = m.Headers
	}
	w.Value, w.Encoding = EncodeValue(m.Value)
	return w
}

// EncodeValue carries a JSON value as it is, any other as a base64 JSON
// string, with its encoding, and no value as null.
func EncodeValue(v []byte) (json.RawMessage, string) {
	switch {
	case v == nil:
		// A Kafka tombstone has no value. An empty but non-nil value
		// still carries bytes and uses the base64 representation.
		return jsonNull, ""
	case utf8.Valid(v) && json.Valid(v):
		return json.RawMessage(v), ""
	}
	s, _ := json.Marshal(base64.StdEncoding.EncodeToString(v))
	return s, EncodingBase64
}

// FormatTime is RFC 3339 in UTC, with milliseconds.
func FormatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}
