package otel

import (
	"context"
	"time"

	"github.com/vimcoders/grpcx"
	"github.com/vimcoders/grpcx/metadata"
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

// WithUnaryServerLimInterceptor combines WithUnaryServerInterceptor's tracing
// behavior with a shared limiter that admits burst requests immediately and then
// replenishes one token per second. Rejected calls return ResourceExhausted and
// do not run the handler; their server span still ends normally.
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

// WithUnaryClientInterceptor returns an interceptor that clones incoming grpcx
// metadata, injects the current W3C TraceContext and forwards the derived context,
// method, messages and gRPC call options unchanged to invoke.
func WithUnaryClientInterceptor() grpcx.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, invoke grpc.ClientConnInterface, opts ...grpc.CallOption) error {
		childCtx := inject(ctx, &propagation.TraceContext{})
		return invoke.Invoke(childCtx, method, req, reply, opts...)
	}
}

// WithUnaryClientLimInterceptor applies a shared client-side limiter before
// injecting TraceContext and invoking the connection. It admits burst requests
// immediately and then replenishes one token per second; rejected calls return
// ResourceExhausted without invoking the connection.
func WithUnaryClientLimInterceptor(burst int) grpcx.UnaryClientInterceptor {
	lim := rate.NewLimiter(rate.Every(time.Second), burst)
	return func(ctx context.Context, method string, req, reply any, invoke grpc.ClientConnInterface, opts ...grpc.CallOption) error {
		if ok := lim.Allow(); !ok {
			return status.ResourceExhausted.Err()
		}
		childCtx := inject(ctx, &propagation.TraceContext{})
		return invoke.Invoke(childCtx, method, req, reply, opts...)
	}
}

// WithCallOptions injects propagation fields from ctx into a fresh metadata map
// and flattens that map into a grpcx CallOptions key/value slice. It does not read
// or mutate metadata already attached to ctx. Map iteration leaves pair order
// unspecified; metadata keys retain their lowercased wire form.
func WithCallOptions(ctx context.Context, propagators propagation.TextMapPropagator) grpcx.CallOption {
	md := make(metadata.MD)
	propagators.Inject(ctx, &md)
	var metadatas []string
	for k, v := range md {
		metadatas = append(metadatas, k, v)
	}
	return &grpcx.CallOptions{
		Metadatas: metadatas,
	}
}
