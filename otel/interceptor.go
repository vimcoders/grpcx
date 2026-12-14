package otel

import (
	"context"
	"time"

	"github.com/vimcoders/grpcx/status"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
)

// WithUnaryServerInterceptor wraps a unary handler with an OpenTelemetry span
// named info.FullMethod. It extracts W3C TraceContext from grpcx metadata when
// present, starts the span with the resulting context, and ends the span after
// the handler returns or panics. Without metadata, extraction leaves ctx
// unchanged. Additional opts are forwarded to every Tracer.Start call; use
// trace.WithSpanKind(trace.SpanKindServer) to identify the span as a server.
// With no options, span creation retains the tracer's defaults.
func WithUnaryServerInterceptor(tracer trace.Tracer, opts ...trace.SpanStartOption) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		childCtx, span := tracer.Start(extract(ctx, &propagation.TraceContext{}), info.FullMethod, opts...)
		defer span.End()
		return handler(childCtx, req)
	}
}

// WithUnaryServerLimInterceptor wraps a unary handler with an OpenTelemetry span
// named info.FullMethod. It extracts W3C TraceContext from grpcx metadata when
// present, starts the span with the resulting context, and ends the span after
// the handler returns or panics. Without metadata, extraction leaves ctx
// unchanged. Additional opts are forwarded to every Tracer.Start call; use
// trace.WithSpanKind(trace.SpanKindServer) to identify the span as a server.
// With no options, span creation retains the tracer's defaults.
func WithUnaryServerLimInterceptor(tracer trace.Tracer, burst int, opts ...trace.SpanStartOption) grpc.UnaryServerInterceptor {
	lim := rate.NewLimiter(rate.Every(time.Second), burst)
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		childCtx, span := tracer.Start(extract(ctx, &propagation.TraceContext{}), info.FullMethod, opts...)
		defer span.End()
		if ok := lim.Allow(); !ok {
			return nil, status.ResourceExhausted.Err()
		}
		return handler(childCtx, req)
	}
}
