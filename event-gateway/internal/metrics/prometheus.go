// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"bytes"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
)

// APIInfo names an active Event API loaded by this replica, even while
// the connection's provider is still unavailable.
type APIInfo struct {
	ID             uuid.UUID
	Slug           string
	ConnectionType string
}

const prefix = "fuseone_event_gateway_"

// series is one sample of a family for one Event API: extra labels after
// event_api_id, and the counter or gauge it reads.
type series struct {
	labels string
	value  func(*Counters) *atomic.Int64
}

type family struct {
	name, help, kind string
	series           []series
	// histogram, for kind "histogram"
	histogram func(*Counters) *Histogram
}

func one(value func(*Counters) *atomic.Int64) []series {
	return []series{{value: value}}
}

var families = []family{
	{name: "produce_requests_total", kind: "counter",
		help:   "REST produce requests sent to the broker.",
		series: one(func(c *Counters) *atomic.Int64 { return &c.ProduceTotal })},
	{name: "produce_errors_total", kind: "counter",
		help:   "REST produce requests the broker refused or did not answer.",
		series: one(func(c *Counters) *atomic.Int64 { return &c.ProduceErrors })},
	{name: "produce_duration_seconds", kind: "histogram",
		help:      "Time the broker took to answer a REST produce request.",
		histogram: func(c *Counters) *Histogram { return &c.ProduceLatency }},
	{name: "consume_requests_total", kind: "counter",
		help:   "REST consume requests answered.",
		series: one(func(c *Counters) *atomic.Int64 { return &c.ConsumeTotal })},
	{name: "consume_messages_total", kind: "counter",
		help:   "Messages returned by REST consume requests.",
		series: one(func(c *Counters) *atomic.Int64 { return &c.ConsumeMessages })},
	{name: "sse_sessions", kind: "gauge",
		help:   "Server-Sent Events streams open now.",
		series: one(func(c *Counters) *atomic.Int64 { return &c.SSEActive })},
	{name: "sse_sessions_total", kind: "counter",
		help:   "Server-Sent Events streams opened.",
		series: one(func(c *Counters) *atomic.Int64 { return &c.SSESessions })},
	{name: "sse_messages_total", kind: "counter",
		help:   "Messages sent on Server-Sent Events streams.",
		series: one(func(c *Counters) *atomic.Int64 { return &c.SSEMessagesSent })},
	{name: "websocket_sessions", kind: "gauge",
		help:   "WebSocket sessions open now.",
		series: one(func(c *Counters) *atomic.Int64 { return &c.WSActive })},
	{name: "websocket_sessions_total", kind: "counter",
		help:   "WebSocket sessions opened.",
		series: one(func(c *Counters) *atomic.Int64 { return &c.WSSessions })},
	{name: "websocket_messages_total", kind: "counter",
		help: "WebSocket messages: in, published by clients; out, delivered to them.",
		series: []series{
			{labels: `direction="in"`, value: func(c *Counters) *atomic.Int64 { return &c.WSMessagesIn }},
			{labels: `direction="out"`, value: func(c *Counters) *atomic.Int64 { return &c.WSMessagesOut }},
		}},
	{name: "webhook_deliveries_total", kind: "counter",
		help: "Webhook deliveries finished: delivered, or failed after the last attempt.",
		series: []series{
			{labels: `result="delivered"`, value: func(c *Counters) *atomic.Int64 { return &c.WebhookSuccess }},
			{labels: `result="failed"`, value: func(c *Counters) *atomic.Int64 { return &c.WebhookFailed }},
		}},
	{name: "webhook_attempt_duration_seconds", kind: "histogram",
		help:      "Time a webhook endpoint took to answer an attempt.",
		histogram: func(c *Counters) *Histogram { return &c.WebhookLatency }},
	{name: "broker_errors_total", kind: "counter",
		help: "Broker failures, by operation: publish (REST produce, WebSocket publish), fetch (REST consume), subscribe (SSE, WebSocket).",
		series: []series{
			{labels: `operation="publish"`, value: func(c *Counters) *atomic.Int64 { return &c.PublishErrors }},
			{labels: `operation="fetch"`, value: func(c *Counters) *atomic.Int64 { return &c.FetchErrors }},
			{labels: `operation="subscribe"`, value: func(c *Counters) *atomic.Int64 { return &c.SubscribeErrors }},
		}},
}

// bucketLabels are the le values of bucketBounds, in seconds.
var bucketLabels = func() [len(bucketBounds)]string {
	var out [len(bucketBounds)]string
	for i, b := range bucketBounds {
		out[i] = strconv.FormatFloat(b.Seconds(), 'g', -1, 64)
	}
	return out
}()

// Handler serves the Prometheus text exposition (format 0.0.4) of every
// Event API's counters, and an info metric naming those apis lists.
func Handler(c *Collector, apis func() []APIInfo) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var buf bytes.Buffer
		write(&buf, c, apis)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
		_, _ = w.Write(buf.Bytes())
	})
}

type entry struct {
	id  string
	ctr *Counters
}

func write(b *bytes.Buffer, c *Collector, apis func() []APIInfo) {
	var entries []entry
	c.each(func(id uuid.UUID, ctr *Counters) { entries = append(entries, entry{id.String(), ctr}) })
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.id, b.id) })

	for _, f := range families {
		name := prefix + f.name
		header(b, name, f.help, f.kind)
		for _, e := range entries {
			if f.kind == "histogram" {
				writeHistogram(b, name, e.id, f.histogram(e.ctr).snapshot())
				continue
			}
			for _, s := range f.series {
				b.WriteString(name)
				b.WriteString(`{event_api_id="`)
				b.WriteString(e.id)
				b.WriteByte('"')
				if s.labels != "" {
					b.WriteByte(',')
					b.WriteString(s.labels)
				}
				b.WriteString("} ")
				b.WriteString(strconv.FormatInt(s.value(e.ctr).Load(), 10))
				b.WriteByte('\n')
			}
		}
	}

	name := prefix + "event_api_info"
	header(b, name, "Active Event APIs loaded by this replica, with slug and connection type.", "gauge")
	if apis == nil {
		return
	}
	infos := slices.Clone(apis())
	slices.SortFunc(infos, func(a, b APIInfo) int { return strings.Compare(a.ID.String(), b.ID.String()) })
	for _, a := range infos {
		b.WriteString(name)
		b.WriteString(`{event_api_id="`)
		b.WriteString(a.ID.String())
		b.WriteString(`",event_api="`)
		b.WriteString(escape(a.Slug))
		b.WriteString(`",connection_type="`)
		b.WriteString(escape(a.ConnectionType))
		b.WriteString("\"} 1\n")
	}
}

func header(b *bytes.Buffer, name, help, kind string) {
	b.WriteString("# HELP ")
	b.WriteString(name)
	b.WriteByte(' ')
	b.WriteString(help)
	b.WriteString("\n# TYPE ")
	b.WriteString(name)
	b.WriteByte(' ')
	b.WriteString(kind)
	b.WriteByte('\n')
}

func writeHistogram(b *bytes.Buffer, name, id string, s histogramSnapshot) {
	for i, le := range bucketLabels {
		b.WriteString(name)
		b.WriteString(`_bucket{event_api_id="`)
		b.WriteString(id)
		b.WriteString(`",le="`)
		b.WriteString(le)
		b.WriteString(`"} `)
		b.WriteString(strconv.FormatUint(s.cumulative[i], 10))
		b.WriteByte('\n')
	}
	count := strconv.FormatUint(s.count, 10)
	b.WriteString(name)
	b.WriteString(`_bucket{event_api_id="`)
	b.WriteString(id)
	b.WriteString(`",le="+Inf"} `)
	b.WriteString(count)
	b.WriteByte('\n')
	b.WriteString(name)
	b.WriteString(`_sum{event_api_id="`)
	b.WriteString(id)
	b.WriteString(`"} `)
	b.WriteString(strconv.FormatFloat(s.sum.Seconds(), 'g', -1, 64))
	b.WriteByte('\n')
	b.WriteString(name)
	b.WriteString(`_count{event_api_id="`)
	b.WriteString(id)
	b.WriteString(`"} `)
	b.WriteString(count)
	b.WriteByte('\n')
}

// escape quotes a label value: backslash, double quote and line feed.
var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func escape(s string) string { return labelEscaper.Replace(s) }
