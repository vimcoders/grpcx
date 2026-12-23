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

func TestUnaryServerInterceptorExtractsRemoteTraceContext(t *testing.T) {
	remote := testSpanContext(true)
	var carrier metadatas
	(&propagation.TraceContext{}).Inject(trace.ContextWithSpanContext(context.Background(), remote), &carrier)
	if carrier.Get("traceparent") == "" {
		t.Fatal("propagator did not inject traceparent")
	}
	ctx := metadata.WithMetadata(context.Background(), carrier.MD)
	tracer := &recordingTracer{}
	interceptor := WithUnaryServerInterceptor(tracer, trace.WithSpanKind(trace.SpanKindServer))
	result, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: api.EchoService_Echo_FullMethodName}, func(handlerCtx context.Context, _ any) (any, error) {
		if handlerCtx != tracer.ctx {
			t.Error("handler context differs from the traced context")
		}
		return "ok", nil
	})
	if err != nil || result != "ok" {
		t.Errorf("interceptor result/error = %v/%v, want ok/nil", result, err)
	}
	if tracer.name != api.EchoService_Echo_FullMethodName {
		t.Errorf("span name = %q, want full method", tracer.name)
	}
	if tracer.config.SpanKind() != trace.SpanKindServer {
		t.Errorf("span kind = %v, want server", tracer.config.SpanKind())
	}
	got := trace.SpanContextFromContext(tracer.ctx)
	if !got.IsRemote() || got.TraceID() != remote.TraceID() {
		t.Errorf("extracted span context = %v, want remote parent %v", got, remote)
	}
	if !tracer.span.ended {
		t.Error("span was not ended after the handler returned")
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
	parent := metadata.Pairs("existing", "keep")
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

var _ propagation.TextMapCarrier = (*metadatas)(nil)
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

func TestMetadatasCarrierReadWrite(t *testing.T) {
	var carrier metadatas
	carrier.Set("Z-Key", "first")
	carrier.Set("A-Key", "second")
	carrier.Set("Z-Key", "last")

	if got := carrier.Get("Z-Key"); got != "first" {
		t.Errorf("Get(Z-Key) = %q, want first matching value", got)
	}
	if got := carrier.Get("z-key"); got != "" {
		t.Errorf("Get(z-key) = %q, want case-sensitive miss", got)
	}
	if got := carrier.Get("missing"); got != "" {
		t.Errorf("Get(missing) = %q, want empty string", got)
	}
	wantKeys := []string{"Z-Key", "A-Key"}
	keys := carrier.Keys()
	if !slices.Equal(keys, wantKeys) {
		t.Errorf("Keys = %v, want %v", keys, wantKeys)
	}
	keys[0] = "changed"
	if carrier.MD[0] != "Z-Key" {
		t.Error("mutating Keys result changed the carrier")
	}

	var empty metadatas
	if empty.Get("missing") != "" || empty.Keys() != nil {
		t.Errorf("empty carrier Get/Keys = %q/%v", empty.Get("missing"), empty.Keys())
	}
}

func TestMetadatasSetCopiesInsteadOfAppending(t *testing.T) {
	shared := make(metadata.MD, 2, 6)
	copy(shared, metadata.MD{"A-Key", "first"})
	carrier := metadatas{MD: shared}
	carrier.Set("B-Key", "second")

	if len(shared) != 2 {
		t.Fatalf("shared length = %d, want 2", len(shared))
	}
	if spare := shared[:cap(shared)][2:]; spare[0] != "" || spare[1] != "" {
		t.Errorf("Set wrote into the caller's spare capacity: %v", spare)
	}
	if got := carrier.Get("B-Key"); got != "second" {
		t.Errorf("carrier Get(B-Key) = %q, want second", got)
	}
	if got := carrier.Get("A-Key"); got != "first" {
		t.Errorf("carrier Get(A-Key) = %q, want the pair it copied in", got)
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
