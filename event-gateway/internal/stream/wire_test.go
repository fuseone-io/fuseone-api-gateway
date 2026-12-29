// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// A value that is JSON travels as JSON; any other value as base64, said
// so in encoding; no value as null.
func TestWireValues(t *testing.T) {
	for _, tc := range []struct {
		value    []byte
		want     string
		encoding string
	}{
		{[]byte(`{"a":1}`), `{"a":1}`, ""},
		{[]byte(` [1, 2] `), `[1,2]`, ""},
		{[]byte(`"text"`), `"text"`, ""},
		{[]byte(`42`), `42`, ""},
		{[]byte("plain text"), `"cGxhaW4gdGV4dA=="`, "base64"},
		{[]byte{0xff, 0x00, 0x01}, `"/wAB"`, "base64"},
		{[]byte(`{"a":`), `"eyJhIjo="`, "base64"},
		{nil, `null`, ""},
		{[]byte{}, `""`, "base64"},
	} {
		w := Message{Value: tc.value}.Wire()
		raw, err := json.Marshal(w)
		if err != nil {
			t.Fatalf("%q: %v", tc.value, err)
		}
		var got struct {
			Value    json.RawMessage `json:"value"`
			Encoding *string         `json:"encoding"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		var compact []byte
		if c, err := compactJSON(got.Value); err == nil {
			compact = c
		}
		if string(compact) != tc.want {
			t.Errorf("%q: value %s, want %s", tc.value, got.Value, tc.want)
		}
		if enc := ""; got.Encoding != nil {
			enc = *got.Encoding
			if enc != tc.encoding {
				t.Errorf("%q: encoding %q, want %q", tc.value, enc, tc.encoding)
			}
		} else if tc.encoding != "" {
			t.Errorf("%q: no encoding, want %q", tc.value, tc.encoding)
		}
	}
}

// Timestamps are RFC 3339 in UTC with milliseconds.
func TestWireTimestamp(t *testing.T) {
	ts := time.Date(2026, 12, 28, 15, 4, 5, 123456789, time.FixedZone("BRT", -3*3600))
	w := Message{Key: []byte("k"), Value: []byte(`1`), Partition: 2, Offset: 7, Timestamp: ts, Headers: map[string]string{"h": "v"}}.Wire()
	if w.Timestamp != "2026-12-28T18:04:05.123Z" || w.Key != "k" || w.Partition != 2 || w.Offset != 7 || w.Headers["h"] != "v" {
		t.Fatalf("%+v", w)
	}
	if got := FormatTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)); got != "2026-01-02T03:04:05.000Z" {
		t.Fatalf("whole second: %s", got)
	}
}

func compactJSON(raw []byte) ([]byte, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// A JetStream message keeps the time the stream stored it; a Core NATS
// message, which has none, the time it arrived.
func TestNATSMessageTime(t *testing.T) {
	stored := time.Date(2026, 12, 28, 10, 0, 0, 5e6, time.UTC)
	js := &nats.Msg{Subject: "orders", Data: []byte("{}"), Sub: &nats.Subscription{},
		Reply: "$JS.ACK.ORDERS.c.1.42.7." + fmt.Sprint(stored.UnixNano()) + ".0"}
	if m := natsMsgToMessage(js, "orders"); !m.Timestamp.Equal(stored) || m.Offset != 42 {
		t.Fatalf("JetStream message at %v offset %d, want %v 42", m.Timestamp, m.Offset, stored)
	}
	before := time.Now()
	m := natsMsgToMessage(&nats.Msg{Subject: "orders"}, "orders")
	if m.Timestamp.Before(before) || m.Timestamp.After(time.Now()) || m.Offset != -1 {
		t.Fatalf("Core message at %v offset %d", m.Timestamp, m.Offset)
	}
}

func TestWireBinaryInQuotes(t *testing.T) {
	v, enc := EncodeValue([]byte{'"', 0xff, '"'})
	if enc != "base64" || string(v) != `"Iv8i"` {
		t.Fatalf("encoding %q, value %q", enc, v)
	}
}
