package otel

import (
	"context"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
)

// WithUnaryServerInterceptor wraps a unary handler with an OpenTelemetry span
// named info.FullMethod. It extracts W3C TraceContext from grpcx metadata when
// present, starts the span with the resulting context, and ends the span after
// the handler returns or panics. Without metadata, extraction leaves ctx
// unchanged. No explicit span kind is set, so the tracer's default applies.
func WithUnaryServerInterceptor(tracer trace.Tracer) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		childCtx, span := tracer.Start(extract(ctx, &propagation.TraceContext{}), info.FullMethod)
		defer span.End()
		return handler(childCtx, req)
	}
}
