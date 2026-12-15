package otel

import (
	"context"
	"time"

	"github.com/vimcoders/grpcx"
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

// WithCallOptions injects propagation fields from ctx into an insertion-ordered
// metadata carrier and returns its key/value pairs as a grpcx CallOptions. Each
// Set call appends one pair, so pair order and duplicate keys are preserved.
// The propagator supplies keys verbatim; this function neither reads nor mutates
// metadata already attached to ctx.
func WithCallOptions(ctx context.Context, propagators propagation.TextMapPropagator) grpcx.CallOption {
	var md Metadatas
	propagators.Inject(ctx, &md)
	return &grpcx.CallOptions{
		Metadatas: md.metadatas,
	}
}

// Metadatas is a TextMapCarrier that records Set calls as ordered key/value
// pairs. Set only appends to that slice. Get and Keys are promoted from the
// embedded TextMapCarrier; a zero-value Metadatas is therefore write-only.
type Metadatas struct {
	metadatas []string
	propagation.TextMapCarrier
}

// Set appends one key/value pair without normalizing or replacing earlier keys.
func (x *Metadatas) Set(k, v string) {
	x.metadatas = append(x.metadatas, k, v)
}
