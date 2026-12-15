package otel

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/vimcoders/grpcx"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// recordingSpan records End without requiring the OpenTelemetry SDK.
type recordingSpan struct {
	noop.Span
	ended bool
}

func (s *recordingSpan) End(...trace.SpanEndOption) { s.ended = true }

// recordingTracer captures Start's context and decoded span configuration.
type recordingTracer struct {
	noop.Tracer
	ctx    context.Context
	name   string
	config trace.SpanConfig
	span   *recordingSpan
}

func (t *recordingTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	t.ctx = ctx
	t.name = name
	t.config = trace.NewSpanStartConfig(opts...)
	t.span = &recordingSpan{}
	return ctx, t.span
}

// testSpanContext returns a valid sampled span context for propagation tests.
func testSpanContext(remote bool) trace.SpanContext {
	return trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3, 4},
		SpanID:     trace.SpanID{5, 6, 7, 8},
		TraceFlags: trace.FlagsSampled,
		Remote:     remote,
	})
}

func TestUnaryServerInterceptorExtractsTraceAndForwardsOptions(t *testing.T) {
	remote := testSpanContext(true)
	carrier := metadata.MD{}
	(propagation.TraceContext{}).Inject(trace.ContextWithRemoteSpanContext(context.Background(), remote), &carrier)
	ctx := metadata.WithMetadata(context.Background(), carrier)
	tracer := &recordingTracer{}
	interceptor := WithUnaryServerInterceptor(tracer, trace.WithSpanKind(trace.SpanKindServer))

	reply, err := interceptor(ctx, "request", &grpc.UnaryServerInfo{FullMethod: "/api.EchoService/Echo"}, func(handlerCtx context.Context, req any) (any, error) {
		if req != "request" {
			t.Errorf("request = %v", req)
		}
		if got := trace.SpanContextFromContext(handlerCtx).TraceID(); got != remote.TraceID() {
			t.Errorf("handler TraceID = %s, want %s", got, remote.TraceID())
		}
		return "reply", nil
	})
	if err != nil || reply != "reply" {
		t.Fatalf("interceptor reply/error = %v/%v", reply, err)
	}
	if tracer.name != "/api.EchoService/Echo" || tracer.config.SpanKind() != trace.SpanKindServer {
		t.Errorf("span name/kind = %q/%v", tracer.name, tracer.config.SpanKind())
	}
	if trace.SpanContextFromContext(tracer.ctx).TraceID() != remote.TraceID() {
		t.Error("tracer did not receive the extracted remote context")
	}
	if !tracer.span.ended {
		t.Error("server span was not ended")
	}
}

func TestUnaryServerInterceptorWithoutMetadataKeepsContext(t *testing.T) {
	ctx := context.Background()
	tracer := &recordingTracer{}
	interceptor := WithUnaryServerInterceptor(tracer)
	_, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{}, func(handlerCtx context.Context, _ any) (any, error) {
		if handlerCtx != ctx {
			t.Error("context changed without metadata")
		}
		return nil, nil
	})
	if err != nil || tracer.ctx != ctx {
		t.Errorf("interceptor error/context = %v/%v", err, tracer.ctx)
	}
}

func TestUnaryServerInterceptorEndsSpanOnPanic(t *testing.T) {
	tracer := &recordingTracer{}
	interceptor := WithUnaryServerInterceptor(tracer)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("handler panic was swallowed")
			}
		}()
		_, _ = interceptor(context.Background(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
			panic("handler")
		})
	}()
	if !tracer.span.ended {
		t.Error("span was not ended during panic unwinding")
	}
}

func TestUnaryClientInterceptorInjectsMetadataAndForwardsCall(t *testing.T) {
	parent := metadata.MD{"existing": "keep"}
	ctx := trace.ContextWithSpanContext(metadata.WithMetadata(context.Background(), parent), testSpanContext(false))
	interceptor := WithUnaryClientInterceptor()
	backendErr := errors.New("backend")
	request := &api.EchoRequest{Message: "request"}
	reply := &api.EchoResponse{}
	calls := 0

	err := interceptor(ctx, api.EchoService_Echo_FullMethodName, request, reply, fakeClientConn{
		invoke: func(childCtx context.Context, method string, req, resp any, opts ...grpc.CallOption) error {
			calls++
			if method != api.EchoService_Echo_FullMethodName || req != request || resp != reply || len(opts) != 1 {
				t.Errorf("forwarded method/request/reply/options = %q/%p/%p/%d", method, req, resp, len(opts))
			}
			md, ok := metadata.GetMetadata(childCtx)
			if !ok || md.Get("existing") != "keep" || md.Get("traceparent") == "" {
				t.Errorf("injected metadata = %v, present=%v", md, ok)
			}
			return backendErr
		},
	}, grpc.WaitForReady(true))
	if !errors.Is(err, backendErr) || calls != 1 {
		t.Errorf("interceptor error/calls = %v/%d", err, calls)
	}
	if parent.Get("traceparent") != "" {
		t.Error("client interceptor mutated the parent metadata map")
	}
}

// orderedPropagator writes mixed-case and duplicate keys in a known order.
type orderedPropagator struct{}

func (orderedPropagator) Inject(_ context.Context, carrier propagation.TextMapCarrier) {
	carrier.Set("Z-Key", "first")
	carrier.Set("A-Key", "second")
	carrier.Set("Z-Key", "last")
}

func (orderedPropagator) Extract(ctx context.Context, _ propagation.TextMapCarrier) context.Context {
	return ctx
}

func (orderedPropagator) Fields() []string { return []string{"Z-Key", "A-Key"} }

var _ propagation.TextMapCarrier = (*Metadatas)(nil)
var _ propagation.TextMapPropagator = orderedPropagator{}

func TestWithCallOptionsInjectsTraceMetadata(t *testing.T) {
	ctx := trace.ContextWithSpanContext(context.Background(), testSpanContext(false))
	option := WithCallOptions(ctx, &propagation.TraceContext{})
	header := &api.CallOptions{}
	grpcx.MergeCallOptions(header, option)
	if len(header.Metadatas) != 2 || header.Metadatas[0] != "traceparent" || header.Metadatas[1] == "" {
		t.Errorf("CallOptions metadata = %v, want one non-empty traceparent pair", header.Metadatas)
	}
}

func TestWithCallOptionsPreservesInjectionOrderAndDuplicateKeys(t *testing.T) {
	option := WithCallOptions(context.Background(), orderedPropagator{})
	header := &api.CallOptions{}
	grpcx.MergeCallOptions(header, option)
	want := []string{"Z-Key", "first", "A-Key", "second", "Z-Key", "last"}
	if !slices.Equal(header.Metadatas, want) {
		t.Errorf("CallOptions metadata = %v, want %v", header.Metadatas, want)
	}
}

func TestUnaryClientLimiterRejectsBeforeInvoke(t *testing.T) {
	interceptor := WithUnaryClientLimInterceptor(1)
	calls := 0
	conn := fakeClientConn{invoke: func(context.Context, string, any, any, ...grpc.CallOption) error {
		calls++
		return nil
	}}
	for i := range 2 {
		err := interceptor(context.Background(), api.EchoService_Echo_FullMethodName, nil, nil, conn)
		if i == 0 && err != nil {
			t.Fatalf("first limited call: %v", err)
		}
		if i == 1 && status.Code(err) != codes.ResourceExhausted {
			t.Errorf("second call code = %v, want ResourceExhausted", status.Code(err))
		}
	}
	if calls != 1 {
		t.Errorf("backend calls = %d, want 1", calls)
	}
}

func TestUnaryServerLimiterRejectsHandlerAndEndsSpans(t *testing.T) {
	tracer := &recordingTracer{}
	interceptor := WithUnaryServerLimInterceptor(tracer, 1)
	handlerCalls := 0
	handler := func(context.Context, any) (any, error) {
		handlerCalls++
		return "ok", nil
	}
	for i := range 2 {
		_, err := interceptor(context.Background(), nil, &grpc.UnaryServerInfo{}, handler)
		if i == 0 && err != nil {
			t.Fatalf("first limited call: %v", err)
		}
		if i == 1 && status.Code(err) != codes.ResourceExhausted {
			t.Errorf("second call code = %v, want ResourceExhausted", status.Code(err))
		}
		if !tracer.span.ended {
			t.Errorf("span %d was not ended", i)
		}
	}
	if handlerCalls != 1 {
		t.Errorf("handler calls = %d, want 1", handlerCalls)
	}
}

// fakeClientConn records unary calls; unrelated interface methods are rejected.
type fakeClientConn struct {
	invoke func(context.Context, string, any, any, ...grpc.CallOption) error
}

func (f fakeClientConn) Invoke(ctx context.Context, method string, req, reply any, opts ...grpc.CallOption) error {
	return f.invoke(ctx, method, req, reply, opts...)
}

func (fakeClientConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Unimplemented.Err()
}
