package otel

import (
	"context"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
)

func WithUnaryServerInterceptor(tracer trace.Tracer) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		childCtx, span := tracer.Start(extract(ctx, &propagation.TraceContext{}), info.FullMethod)
		defer span.End()
		return handler(childCtx, req)
	}
}
