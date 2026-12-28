// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/fuseone/event-gateway/internal/repository"
)

const tracerName = "github.com/fuseone/event-gateway"

// brokerSpan starts the span of a call to the broker, under the request's
// span and with its tracer provider: without tracing it records nothing.
// operation is "send" or "receive".
func brokerSpan(ctx context.Context, api *repository.EventApiWithConnection, operation string, kind trace.SpanKind) (context.Context, trace.Span) {
	tracer := trace.SpanFromContext(ctx).TracerProvider().Tracer(tracerName)
	return tracer.Start(ctx, operation+" "+api.TopicName, trace.WithSpanKind(kind),
		trace.WithAttributes(
			attribute.String("messaging.system", api.Connection.ConnectionType),
			attribute.String("messaging.destination.name", api.TopicName),
			attribute.String("messaging.operation.type", operation),
			attribute.String("fuseone.event_api", api.Slug),
		))
}

// endSpan ends a broker span, recording err.
func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}
