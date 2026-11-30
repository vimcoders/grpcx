package grpcx

import (
	"context"
	"errors"
	"testing"

	"github.com/vimcoders/grpcx/balancer"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"github.com/vimcoders/grpcx/transport"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// fakePicker records every pick and hands out one fixed round tripper.
type fakePicker struct {
	rt     transport.RoundTripper
	err    error
	picks  []balancer.PickInfo
	closes int
}

// Pick implements balancer.Picker.
func (p *fakePicker) Pick(_ context.Context, info balancer.PickInfo) (transport.RoundTripper, error) {
	p.picks = append(p.picks, info)
	if p.err != nil {
		return nil, p.err
	}
	return p.rt, nil
}

// Close implements io.Closer.
func (p *fakePicker) Close() error {
	p.closes++
	return nil
}

// fakeRT stands in for one dialed backend: it records what it is handed and
// returns whatever the test configured.
type fakeRT struct {
	payload   []byte
	rtCalls   int
	rtErr     error
	invoked   string
	invokeErr error
	closes    int
}

// RoundTrip implements transport.RoundTripper.
func (f *fakeRT) RoundTrip(_ context.Context, b []byte, _ ...transport.CallOption) (transport.Buffer, error) {
	f.payload = append(f.payload[:0], b...)
	f.rtCalls++
	return nil, f.rtErr
}

// Ping implements transport.RoundTripper.
func (f *fakeRT) Ping(context.Context) error { return nil }

// Invoke implements grpc.ClientConnInterface.
func (f *fakeRT) Invoke(_ context.Context, method string, _, _ any, _ ...grpc.CallOption) error {
	f.invoked = method
	return f.invokeErr
}

// NewStream implements grpc.ClientConnInterface.
func (f *fakeRT) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Unimplemented.Err()
}

// Close implements io.Closer.
func (f *fakeRT) Close() error {
	f.closes++
	return nil
}

// TestRoundTripPicksWithoutMethodName covers the load-balancing contract: the
// pick names no method, because backends come from the K8s Service or DNS and
// every endpoint is equally eligible.
func TestRoundTripPicksWithoutMethodName(t *testing.T) {
	p := &fakePicker{rt: &fakeRT{}}
	c := &client{Picker: p}
	if _, err := c.RoundTrip(context.Background(), []byte("x")); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if len(p.picks) != 1 {
		t.Fatalf("picked %d times, want 1", len(p.picks))
	}
	if got := p.picks[0]; got != (balancer.PickInfo{}) {
		t.Errorf("PickInfo = %+v, want the zero value", got)
	}
}

// TestRoundTripForwardsThePayload covers the framed path: the bytes reach the
// picked backend unchanged.
func TestRoundTripForwardsThePayload(t *testing.T) {
	rt := &fakeRT{}
	c := &client{Picker: &fakePicker{rt: rt}}
	if _, err := c.RoundTrip(context.Background(), []byte("payload")); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if rt.rtCalls != 1 {
		t.Errorf("backend saw %d round trips, want 1", rt.rtCalls)
	}
	if string(rt.payload) != "payload" {
		t.Errorf("payload = %q, want %q", rt.payload, "payload")
	}
}

// TestRoundTripReportsPickError covers an empty balancer: the pick error is the
// call's error.
func TestRoundTripReportsPickError(t *testing.T) {
	boom := errors.New("no backend")
	c := &client{Picker: &fakePicker{err: boom}}
	if _, err := c.RoundTrip(context.Background(), nil); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}

// TestInvokeHandsTheCallToTheInterceptor covers the unary path: the interceptor
// sees the method, both values and the caller's options, plus the backend the
// call was picked for.
func TestInvokeHandsTheCallToTheInterceptor(t *testing.T) {
	var (
		gotMethod string
		gotReq    any
		gotReply  any
		gotOpts   []grpc.CallOption
		gotInvoke grpc.ClientConnInterface
	)
	req, reply := &api.EchoRequest{}, &api.EchoResponse{}
	opt := grpc.StaticMethod()
	rt := &fakeRT{}
	c := &client{Picker: &fakePicker{rt: rt}}
	c.unaryInt = func(_ context.Context, method string, req, reply any, invoke grpc.ClientConnInterface, opts ...grpc.CallOption) error {
		gotMethod, gotReq, gotReply, gotOpts, gotInvoke = method, req, reply, opts, invoke
		return nil
	}
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, req, reply, opt); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if gotMethod != api.EchoService_Echo_FullMethodName {
		t.Errorf("method = %q, want the call's method", gotMethod)
	}
	if gotReq != req || gotReply != reply {
		t.Errorf("req/reply = %p/%p, want the caller's %p/%p", gotReq, gotReply, req, reply)
	}
	if len(gotOpts) != 1 || gotOpts[0] != opt {
		t.Errorf("opts = %v, want the caller's one option", gotOpts)
	}
	if gotInvoke != grpc.ClientConnInterface(rt) {
		t.Errorf("interceptor got %v, want the picked backend", gotInvoke)
	}
}

// TestInvokeReportsTheInterceptorError covers a failing interceptor: its error
// is the call's error.
func TestInvokeReportsTheInterceptorError(t *testing.T) {
	boom := errors.New("interceptor")
	c := &client{Picker: &fakePicker{rt: &fakeRT{}}}
	c.unaryInt = func(context.Context, string, any, any, grpc.ClientConnInterface, ...grpc.CallOption) error {
		return boom
	}
	if err := c.Invoke(context.Background(), "/x/Y", nil, nil); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}

// TestInvokeReportsThePickError covers an empty balancer: Invoke fails before
// the interceptor runs.
func TestInvokeReportsThePickError(t *testing.T) {
	boom := errors.New("no backend")
	called := false
	c := &client{Picker: &fakePicker{err: boom}}
	c.unaryInt = func(context.Context, string, any, any, grpc.ClientConnInterface, ...grpc.CallOption) error {
		called = true
		return nil
	}
	if err := c.Invoke(context.Background(), "/x/Y", nil, nil); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
	if called {
		t.Error("the interceptor ran after a failed pick")
	}
}

// TestDefaultInterceptorForwardsToThePickedBackend covers the shape of the
// interceptor DialContext installs: it hands the call to the backend Invoke
// picked, so a unary call never lands back on the client itself.
func TestDefaultInterceptorForwardsToThePickedBackend(t *testing.T) {
	rt := &fakeRT{}
	c := &client{Picker: &fakePicker{rt: rt}}
	c.unaryInt = func(ctx context.Context, method string, req, reply any, invoke grpc.ClientConnInterface, opts ...grpc.CallOption) error {
		return invoke.Invoke(ctx, method, req, reply, opts...)
	}
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, nil, nil); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if rt.invoked != api.EchoService_Echo_FullMethodName {
		t.Errorf("backend invoked %q, want the call's method", rt.invoked)
	}
}

// TestOptionsAppendToTheTransportList covers the option wrappers: each one
// stores a transport option, and none of them set a codec field on the client.
func TestOptionsAppendToTheTransportList(t *testing.T) {
	c := &client{}
	WithCodec(nil)(c)
	WithTimeout(0)(c)
	WithMaxStreams(0)(c)
	WithBufSize(0)(c)
	if got := len(c.opts); got != 4 {
		t.Errorf("opts = %d, want 4", got)
	}
}

// TestWithUnaryClientInterceptorReplacesTheDefault covers the only option that
// writes a client field instead of a transport one.
func TestWithUnaryClientInterceptorReplacesTheDefault(t *testing.T) {
	called := false
	i := func(context.Context, string, any, any, grpc.ClientConnInterface, ...grpc.CallOption) error {
		called = true
		return nil
	}
	c := &client{Picker: &fakePicker{rt: &fakeRT{}}}
	WithUnaryClientInterceptor(i)(c)
	if err := c.Invoke(context.Background(), "/x/Y", nil, nil); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !called {
		t.Error("the installed interceptor was not called")
	}
}

// TestCloseClosesThePicker covers teardown: the picker owns the keepalive loop,
// so closing the client closes it.
func TestCloseClosesThePicker(t *testing.T) {
	p := &fakePicker{}
	c := &client{Picker: p}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if p.closes != 1 {
		t.Errorf("picker closed %d times, want 1", p.closes)
	}
}

// TestNewStreamIsUnimplemented covers the unary-only client: streaming never
// reaches a backend.
func TestNewStreamIsUnimplemented(t *testing.T) {
	c := &client{Picker: &fakePicker{rt: &fakeRT{}}}
	_, err := c.NewStream(context.Background(), &grpc.StreamDesc{}, "/x/Y")
	if got := status.Code(err); got != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", got)
	}
}

// TestMergeCallOptionsInOrder covers the framed header builder: a later option
// overrides an earlier one, Metadatas accumulate, and StreamID only fills an
// empty slot.
func TestMergeCallOptionsInOrder(t *testing.T) {
	var opt api.CallOptions
	MergeCallOptions(&opt,
		&CallOptions{FullMethodName: "/api.EchoService/Echo", Metadatas: []string{"a", "1"}},
		&CallOptions{FullMethodName: "/api.PingService/Ping", Metadatas: []string{"b", "2"}},
	)
	if opt.FullMethodName != "/api.PingService/Ping" {
		t.Errorf("FullMethodName = %q, want the last option's", opt.FullMethodName)
	}
	if len(opt.Metadatas) != 4 {
		t.Errorf("Metadatas = %v, want both options appended", opt.Metadatas)
	}

	streamed := api.CallOptions{StreamID: 7}
	MergeCallOptions(&streamed, &CallOptions{StreamID: 9})
	if streamed.StreamID != 7 {
		t.Errorf("StreamID = %d, want the header's own 7", streamed.StreamID)
	}
}

// TestMergeCallOptionsSubstitutesNoDefault covers the merge rule: an option that
// names nothing leaves the header empty, so the call site still sees that no
// timeout or encoding was asked for.
func TestMergeCallOptionsSubstitutesNoDefault(t *testing.T) {
	var opt api.CallOptions
	MergeCallOptions(&opt, &CallOptions{})
	if opt.Timeout != 0 {
		t.Errorf("Timeout = %d, want 0", opt.Timeout)
	}
	if opt.EncodingName != "" {
		t.Errorf("EncodingName = %q, want empty", opt.EncodingName)
	}
}
