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

// testBuffer is a Buffer over bytes no pool owns, so a fake transport can hand a
// reply back without reaching into the transport package.
type testBuffer struct{ data []byte }

// Free does nothing.
func (b *testBuffer) Free() {}

// ReadOnlyData returns the bytes.
func (b *testBuffer) ReadOnlyData() []byte { return b.data }

// fakeRoundTripper stands in for a dialed transport: every method the client can
// reach is a hook, so a test decides what the call sees.
type fakeRoundTripper struct {
	roundTrip func(context.Context, []byte, ...transport.CallOption) (transport.Buffer, error)
	invoke    func(context.Context, string, any, any, ...grpc.CallOption) error
	ping      func(context.Context) error
	closed    bool
}

// RoundTrip runs the hook.
func (f *fakeRoundTripper) RoundTrip(ctx context.Context, b []byte, opts ...transport.CallOption) (transport.Buffer, error) {
	if f.roundTrip == nil {
		return nil, status.Unimplemented.Err()
	}
	return f.roundTrip(ctx, b, opts...)
}

// Invoke runs the hook.
func (f *fakeRoundTripper) Invoke(ctx context.Context, method string, req, reply any, opts ...grpc.CallOption) error {
	if f.invoke == nil {
		return status.Unimplemented.Err()
	}
	return f.invoke(ctx, method, req, reply, opts...)
}

// NewStream is not implemented by the fake either.
func (f *fakeRoundTripper) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Unimplemented.Err()
}

// Ping runs the hook.
func (f *fakeRoundTripper) Ping(ctx context.Context) error {
	if f.ping == nil {
		return nil
	}
	return f.ping(ctx)
}

// Close records the call.
func (f *fakeRoundTripper) Close() error {
	f.closed = true
	return nil
}

// fakePicker stands in for the balancer: it answers every pick with one transport
// or with an error, and records its own close.
type fakePicker struct {
	rt     transport.RoundTripper
	err    error
	picks  int
	closed bool
}

// Pick returns the configured answer.
func (p *fakePicker) Pick(context.Context, balancer.PickInfo) (transport.RoundTripper, error) {
	p.picks++
	if p.err != nil {
		return nil, p.err
	}
	return p.rt, nil
}

// Close records the call and closes the transport it hands out.
func (p *fakePicker) Close() error {
	p.closed = true
	if p.rt != nil {
		return p.rt.Close()
	}
	return nil
}

// passThrough is the default unary interceptor: it hands the call straight to the
// connection Invoke passes it.
var passThrough UnaryClientInterceptor = func(ctx context.Context, method string, req, reply any, invoke grpc.ClientConnInterface, opts ...grpc.CallOption) error {
	return invoke.Invoke(ctx, method, req, reply, opts...)
}

// TestMergeCallOptionsFollowsTheOrder covers the re-export: it is the transport
// merge, so the later option wins a field and a zero leaves the earlier value
// alone.
func TestMergeCallOptionsFollowsTheOrder(t *testing.T) {
	opt := api.CallOptions{}
	MergeCallOptions(&opt,
		&CallOptions{FullMethodName: "/first", Timeout: 3},
		&CallOptions{FullMethodName: "/second"},
	)

	if got := opt.FullMethodName; got != "/second" {
		t.Errorf("FullMethodName = %q, want /second", got)
	}
	if got := opt.Timeout; got != 3 {
		t.Errorf("Timeout = %d, want the earlier 3", got)
	}
}

// TestMergeCallOptionsKeepsAnExistingStreamID covers the reversed field: a header
// that already carries an id keeps it, so a caller cannot move a frame onto
// another stream.
func TestMergeCallOptionsKeepsAnExistingStreamID(t *testing.T) {
	opt := api.CallOptions{StreamID: 3}
	MergeCallOptions(&opt, &CallOptions{StreamID: 8})
	if got := opt.StreamID; got != 3 {
		t.Errorf("StreamID = %d, want the existing 3", got)
	}

	opt = api.CallOptions{}
	MergeCallOptions(&opt, &CallOptions{StreamID: 8})
	if got := opt.StreamID; got != 8 {
		t.Errorf("StreamID = %d, want the option's 8", got)
	}
}

// TestMergeCallOptionsSubstitutesNoDefault covers the promise the doc makes: an
// empty list leaves the header untouched, so the call site still knows no timeout
// or encoding was named.
func TestMergeCallOptionsSubstitutesNoDefault(t *testing.T) {
	opt := api.CallOptions{}
	MergeCallOptions(&opt)

	if opt.Timeout != 0 || opt.EncodingName != "" {
		t.Errorf("header names timeout=%d encoding=%q, want every field left at zero", opt.Timeout, opt.EncodingName)
	}
}

// TestWithUnaryClientInterceptorStoresTheInterceptor covers the option: it lands on
// the client field Invoke reads.
func TestWithUnaryClientInterceptorStoresTheInterceptor(t *testing.T) {
	called := false
	i := func(ctx context.Context, method string, req, reply any, invoke grpc.ClientConnInterface, opts ...grpc.CallOption) error {
		called = true
		return nil
	}

	c := client{}
	WithUnaryClientInterceptor(i)(&c)
	if err := c.unaryInt(context.Background(), "/m", nil, nil, nil); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if !called {
		t.Error("the stored interceptor never ran")
	}
}

// TestOptionsAppendTransportOptions covers the option shape: every client option
// that configures the transport appends one entry, and none of them dials.
func TestOptionsAppendTransportOptions(t *testing.T) {
	c := client{}
	WithCodec(nil)(&c)
	WithTimeout(0)(&c)
	WithMaxStreams(0)(&c)

	if got := len(c.opts); got != 3 {
		t.Errorf("client holds %d transport options, want 3", got)
	}
}

// TestInvokeHandsTheCallToTheInterceptor covers the unary path: the pick happens
// first, and the interceptor receives the transport it produced plus the caller's
// options.
func TestInvokeHandsTheCallToTheInterceptor(t *testing.T) {
	var sawMethod string
	rt := &fakeRoundTripper{
		invoke: func(_ context.Context, method string, req, reply any, _ ...grpc.CallOption) error {
			sawMethod = method
			*(reply.(*api.EchoResponse)) = api.EchoResponse{Message: "reply"}
			return nil
		},
	}
	p := &fakePicker{rt: rt}
	c := &client{Picker: p, unaryInt: passThrough}

	resp := api.EchoResponse{}
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if p.picks != 1 {
		t.Errorf("picked %d times, want 1", p.picks)
	}
	if sawMethod != api.EchoService_Echo_FullMethodName {
		t.Errorf("transport saw %q, want the echo method", sawMethod)
	}
	if resp.Message != "reply" {
		t.Errorf("reply = %q, want reply", resp.Message)
	}
}

// TestInvokeReportsAPickFailure covers the failure before the call: no transport
// means no interceptor run, and the picker's error is what the caller sees.
func TestInvokeReportsAPickFailure(t *testing.T) {
	pickErr := status.Unavailable.Err()
	ran := false
	c := &client{Picker: &fakePicker{err: pickErr}, unaryInt: func(context.Context, string, any, any, grpc.ClientConnInterface, ...grpc.CallOption) error {
		ran = true
		return nil
	}}

	err := c.Invoke(context.Background(), "/m", nil, nil)
	if err == nil {
		t.Fatal("Invoke succeeded without a transport")
	}
	if code := status.Code(err); code != codes.Unavailable {
		t.Errorf("error code = %v, want the picker's Unavailable", code)
	}
	if ran {
		t.Error("the interceptor ran without a transport")
	}
}

// TestRoundTripHandsTheFrameToThePicker covers the framed path: the bytes and the
// options reach the picked transport, and its reply comes back untouched.
func TestRoundTripHandsTheFrameToThePicker(t *testing.T) {
	var sawBody []byte
	var sawMethod string
	rt := &fakeRoundTripper{
		roundTrip: func(_ context.Context, b []byte, opts ...transport.CallOption) (transport.Buffer, error) {
			sawBody = append([]byte(nil), b...)
			out := api.CallOptions{}
			for _, o := range opts {
				transport.MergeCallOptions(&out, o)
			}
			sawMethod = out.FullMethodName
			return &testBuffer{data: []byte("reply")}, nil
		},
	}
	c := &client{Picker: &fakePicker{rt: rt}}

	b, err := c.RoundTrip(context.Background(), []byte("body"), &CallOptions{FullMethodName: "/m"})
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer b.Free()
	if string(sawBody) != "body" {
		t.Errorf("transport saw %q, want body", sawBody)
	}
	if sawMethod != "/m" {
		t.Errorf("transport saw method %q, want /m", sawMethod)
	}
	if got := string(b.ReadOnlyData()); got != "reply" {
		t.Errorf("reply = %q, want reply", got)
	}
}

// TestRoundTripReportsAPickFailure covers the framed failure: a pick that fails
// returns nothing to free.
func TestRoundTripReportsAPickFailure(t *testing.T) {
	c := &client{Picker: &fakePicker{err: status.Unavailable.Err()}}

	b, err := c.RoundTrip(context.Background(), []byte("body"))
	if err == nil {
		t.Fatal("RoundTrip succeeded without a transport")
	}
	if b != nil {
		t.Error("RoundTrip returned a buffer with an error")
	}
}

// TestNewStreamRejectsEveryStream covers the interface promise: grpcx carries
// unary calls only, so a stream request is refused before a descriptor or a
// method is looked at.
func TestNewStreamRejectsEveryStream(t *testing.T) {
	c := &client{Picker: &fakePicker{rt: &fakeRoundTripper{}}}

	_, err := c.NewStream(context.Background(), &grpc.StreamDesc{}, "/m")
	if err == nil {
		t.Fatal("NewStream handed out a stream")
	}
	if code := status.Code(err); code != codes.Unimplemented {
		t.Errorf("error code = %v, want Unimplemented", code)
	}
}

// TestCloseClosesThePicker covers teardown: the picker's close is what stops the
// keepalive loop, so the client has nothing else to release.
func TestCloseClosesThePicker(t *testing.T) {
	p := &fakePicker{rt: &fakeRoundTripper{}}
	c := &client{Picker: p}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !p.closed {
		t.Error("Close did not reach the picker")
	}
	if !p.rt.(*fakeRoundTripper).closed {
		t.Error("Close did not reach the transport behind the picker")
	}
}

// TestClientImplementsTheInterface covers the compile-time promise the package
// makes: the unexported client is what DialContext returns.
func TestClientImplementsTheInterface(t *testing.T) {
	var _ ClientConnInterface = (*client)(nil)
}

// TestInvokeReportsAPlainFailureAsUnknown covers the error path: an error that
// carries no status is reported as Unknown instead of being swallowed.
func TestInvokeReportsAPlainFailureAsUnknown(t *testing.T) {
	rt := &fakeRoundTripper{
		invoke: func(context.Context, string, any, any, ...grpc.CallOption) error {
			return errors.New("plain failure")
		},
	}
	c := &client{Picker: &fakePicker{rt: rt}, unaryInt: passThrough}

	err := c.Invoke(context.Background(), "/m", nil, nil)
	if err == nil {
		t.Fatal("Invoke swallowed the failure")
	}
	if code := status.Code(err); code != codes.Unknown {
		t.Errorf("error code = %v, want Unknown", code)
	}
}
