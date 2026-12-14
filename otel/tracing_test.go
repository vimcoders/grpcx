package otel

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/vimcoders/grpcx/metadata"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
)

func testSpanContext() oteltrace.SpanContext {
	return oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    oteltrace.TraceID{0x01},
		SpanID:     oteltrace.SpanID{0x02},
		TraceFlags: oteltrace.FlagsSampled,
	})
}

func testTraceparent(sc oteltrace.SpanContext) string {
	return fmt.Sprintf("00-%s-%s-%s", sc.TraceID(), sc.SpanID(), sc.TraceFlags())
}

func TestInvokeInjectsTraceContextIntoClonedMetadata(t *testing.T) {
	conn := &fakeConn{}
	c := &Client{desc: []desc{route(service("api.EchoService", "Echo"), conn)}}
	parent := testSpanContext()
	carrier := metadata.Pairs("User-Key", "value")
	ctx := oteltrace.ContextWithSpanContext(metadata.WithMetadata(context.Background(), carrier), parent)

	if err := c.Invoke(ctx, "/api.EchoService/Echo", nil, nil); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	got, ok := metadata.GetMetadata(conn.invokeCtx)
	if !ok {
		t.Fatal("forwarded context has no grpcx metadata")
	}
	if value := got.Get("user-key"); value != "value" {
		t.Errorf("existing metadata = %q, want value", value)
	}
	if value := got.Get("traceparent"); value != testTraceparent(parent) {
		t.Errorf("traceparent = %q, want %q", value, testTraceparent(parent))
	}
	if _, present := carrier["traceparent"]; present {
		t.Error("injection modified the parent context's metadata instead of its clone")
	}
	got.Set("Clone-Write", "isolated")
	if _, present := carrier["clone-write"]; present {
		t.Error("writing forwarded metadata reached the parent map")
	}
}

func TestRoundTripInjectsTraceContextWithoutExistingMetadata(t *testing.T) {
	conn := &fakeConn{}
	c := &Client{desc: []desc{route(service("api.EchoService", "Echo"), conn)}}
	parent := testSpanContext()
	ctx := oteltrace.ContextWithSpanContext(context.Background(), parent)

	if _, err := c.RoundTrip(ctx, "/api.EchoService/Echo", nil); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	got, ok := metadata.GetMetadata(conn.roundTripCtx)
	if !ok {
		t.Fatal("forwarded context has no injected metadata")
	}
	if value := got.Get("traceparent"); value != testTraceparent(parent) {
		t.Errorf("traceparent = %q, want %q", value, testTraceparent(parent))
	}
}

func TestNewStreamForwardsContextWithoutInjection(t *testing.T) {
	conn := &fakeConn{}
	c := &Client{desc: []desc{route(service("api.EchoService", "Watch"), conn)}}
	ctx := oteltrace.ContextWithSpanContext(context.Background(), testSpanContext())

	_, _ = c.NewStream(ctx, &grpc.StreamDesc{StreamName: "Watch"}, "/api.EchoService/Watch")
	if conn.streamCtx != ctx {
		t.Error("NewStream derived a new context instead of forwarding ctx unchanged")
	}
	if _, ok := metadata.GetMetadata(conn.streamCtx); ok {
		t.Error("NewStream unexpectedly injected metadata")
	}
}

// recordingTracer captures the exact context, name and start options passed to
// Tracer.Start.
type recordingTracer struct {
	embedded.Tracer
	ctx          context.Context
	name         string
	startOptions []oteltrace.SpanStartOption
	span         *recordingSpan
}

func (t *recordingTracer) Start(ctx context.Context, name string, opts ...oteltrace.SpanStartOption) (context.Context, oteltrace.Span) {
	t.ctx = ctx
	t.name = name
	t.startOptions = opts
	t.span = &recordingSpan{}
	return ctx, t.span
}

// recordingSpan embeds the inert no-op implementation and overrides only End.
type recordingSpan struct {
	noop.Span
	ended int
}

func (s *recordingSpan) End(...oteltrace.SpanEndOption) { s.ended++ }

func TestUnaryServerInterceptorExtractsRemoteParentAndEndsSpan(t *testing.T) {
	parent := testSpanContext()
	ctx := metadata.WithMetadata(context.Background(), metadata.Pairs("Traceparent", testTraceparent(parent)))
	tracer := &recordingTracer{}
	handlerErr := errors.New("handler failure")
	handlerCalls := 0

	interceptor := WithUnaryServerInterceptor(tracer, math.MaxUint32)
	reply, err := interceptor(ctx, "request", &grpc.UnaryServerInfo{FullMethod: "/api.EchoService/Echo"}, func(handlerCtx context.Context, req any) (any, error) {
		handlerCalls++
		if handlerCtx != tracer.ctx {
			t.Error("handler did not receive the context returned by Tracer.Start")
		}
		if req != "request" {
			t.Errorf("request = %v, want request", req)
		}
		return "reply", handlerErr
	})
	if reply != "reply" || !errors.Is(err, handlerErr) {
		t.Errorf("handler result = %v, %v, want reply and handler failure", reply, err)
	}
	if handlerCalls != 1 {
		t.Errorf("handler calls = %d, want 1", handlerCalls)
	}
	if tracer.name != "/api.EchoService/Echo" {
		t.Errorf("span name = %q, want full method", tracer.name)
	}
	if tracer.span == nil || tracer.span.ended != 1 {
		t.Errorf("span End calls = %v, want exactly 1", tracer.span)
	}
	extracted := oteltrace.SpanContextFromContext(tracer.ctx)
	if extracted.TraceID() != parent.TraceID() || extracted.SpanID() != parent.SpanID() {
		t.Errorf("extracted parent = %v, want %v", extracted, parent)
	}
	if !extracted.IsRemote() {
		t.Error("extracted parent is not marked remote")
	}
}

func TestUnaryServerInterceptorForwardsSpanStartOptions(t *testing.T) {
	tracer := &recordingTracer{}
	interceptor := WithUnaryServerInterceptor(
		tracer, math.MaxUint32,
		oteltrace.WithSpanKind(oteltrace.SpanKindServer),
		oteltrace.WithNewRoot(),
	)
	if _, err := interceptor(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/options"}, func(context.Context, any) (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	config := oteltrace.NewSpanStartConfig(tracer.startOptions...)
	if config.SpanKind() != oteltrace.SpanKindServer {
		t.Errorf("span kind = %v, want Server", config.SpanKind())
	}
	if !config.NewRoot() {
		t.Error("WithNewRoot was not forwarded to Tracer.Start")
	}
	if tracer.span == nil || tracer.span.ended != 1 {
		t.Errorf("span End calls = %v, want exactly 1", tracer.span)
	}
}

func TestUnaryServerInterceptorEndsSpanOnPanic(t *testing.T) {
	tracer := &recordingTracer{}
	interceptor := WithUnaryServerInterceptor(tracer, math.MaxUint32)
	defer func() {
		if recover() == nil {
			t.Error("handler panic was not propagated")
		}
		if tracer.span == nil || tracer.span.ended != 1 {
			t.Errorf("span End calls = %v, want exactly 1 after panic", tracer.span)
		}
	}()
	_, _ = interceptor(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/panic"}, func(context.Context, any) (any, error) {
		panic("handler panic")
	})
}

func TestUnaryServerInterceptorWithoutMetadataUsesOriginalContext(t *testing.T) {
	ctx := context.Background()
	tracer := &recordingTracer{}
	handlerCalls := 0

	interceptor := WithUnaryServerInterceptor(tracer, math.MaxUint32)
	if _, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/without-metadata"}, func(context.Context, any) (any, error) {
		handlerCalls++
		return nil, nil
	}); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if tracer.ctx != ctx {
		t.Error("extraction without metadata changed the original context")
	}
	if extracted := oteltrace.SpanContextFromContext(tracer.ctx); extracted.IsValid() {
		t.Errorf("unexpected parent without metadata: %v", extracted)
	}
	if handlerCalls != 1 || tracer.span == nil || tracer.span.ended != 1 {
		t.Errorf("handler/End calls = %d/%v, want 1/1", handlerCalls, tracer.span)
	}
}
