package grpcx

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/balancer"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/mem"
	"github.com/vimcoders/grpcx/status"
	"github.com/vimcoders/grpcx/transport"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// testBuffer is a Buffer over bytes no pool owns, so a fake connection can hand a
// reply back without reaching into the transport package.
type testBuffer struct{ data []byte }

// Free does nothing.
func (b *testBuffer) Free() {}

// ReadOnlyData returns the bytes.
func (b *testBuffer) ReadOnlyData() []byte { return b.data }

// fakeClientConn stands in for a dialed connection: every method the client can
// reach is a hook, so a test decides what the call sees.
type fakeClientConn struct {
	roundTrip func(context.Context, string, []byte, ...transport.CallOption) (mem.Buffer, error)
	invoke    func(context.Context, string, any, any, ...grpc.CallOption) error
	newStream func(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error)
	closed    bool
}

// RoundTrip runs the hook.
func (f *fakeClientConn) RoundTrip(ctx context.Context, method string, b []byte, opts ...transport.CallOption) (mem.Buffer, error) {
	if f.roundTrip == nil {
		return nil, status.Unimplemented.Err()
	}
	return f.roundTrip(ctx, method, b, opts...)
}

// Invoke runs the hook.
func (f *fakeClientConn) Invoke(ctx context.Context, method string, req, reply any, opts ...grpc.CallOption) error {
	if f.invoke == nil {
		return status.Unimplemented.Err()
	}
	return f.invoke(ctx, method, req, reply, opts...)
}

// NewStream runs the hook, or reports Unimplemented when none is set.
func (f *fakeClientConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	if f.newStream == nil {
		return nil, status.Unimplemented.Err()
	}
	return f.newStream(ctx, desc, method, opts...)
}

// Close records the call.
func (f *fakeClientConn) Close() error {
	f.closed = true
	return nil
}

// fakePicker stands in for the balancer: it answers every pick with one
// connection or with an error, and records its own close.
type fakePicker struct {
	rt     transport.ClientConnInterface
	err    error
	picks  int
	closed bool
}

// Pick returns the configured answer.
func (p *fakePicker) Pick(context.Context, balancer.PickInfo) (transport.ClientConnInterface, error) {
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
var passThrough UnaryClientInterceptor = func(ctx context.Context, method string, req, reply any, cc grpc.ClientConnInterface, opts ...grpc.CallOption) error {
	return cc.Invoke(ctx, method, req, reply, opts...)
}

// TestMergeCallOptionsFollowsTheOrder covers the re-export: it is the transport
// merge, so a later non-zero ordinary field wins while FullMethodName keeps its
// first non-zero value.
func TestMergeCallOptionsFollowsTheOrder(t *testing.T) {
	opt := api.CallOptions{}
	MergeCallOptions(&opt,
		&CallOptions{FullMethodName: "/first", Timeout: 3},
		&CallOptions{FullMethodName: "/second"},
	)

	if got := opt.FullMethodName; got != "/first" {
		t.Errorf("FullMethodName = %q, want /first", got)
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
	i := func(ctx context.Context, method string, req, reply any, cc grpc.ClientConnInterface, opts ...grpc.CallOption) error {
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
	rt := &fakeClientConn{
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
	rt := &fakeClientConn{
		roundTrip: func(_ context.Context, method string, b []byte, opts ...transport.CallOption) (mem.Buffer, error) {
			sawBody = append([]byte(nil), b...)
			sawMethod = method
			return &testBuffer{data: []byte("reply")}, nil
		},
	}
	c := &client{Picker: &fakePicker{rt: rt}}

	b, err := c.RoundTrip(context.Background(), "/m", []byte("body"), &CallOptions{FullMethodName: "/option"})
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

	b, err := c.RoundTrip(context.Background(), "/m", []byte("body"))
	if err == nil {
		t.Fatal("RoundTrip succeeded without a transport")
	}
	if b != nil {
		t.Error("RoundTrip returned a buffer with an error")
	}
}

// TestNewStreamPropagatesTransportRejection verifies that a picked transport's
// descriptor rejection is returned unchanged to the caller.
func TestNewStreamPropagatesTransportRejection(t *testing.T) {
	c := &client{Picker: &fakePicker{rt: &fakeClientConn{}}}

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
	p := &fakePicker{rt: &fakeClientConn{}}
	c := &client{Picker: p}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !p.closed {
		t.Error("Close did not reach the picker")
	}
	if !p.rt.(*fakeClientConn).closed {
		t.Error("Close did not reach the transport behind the picker")
	}
}

// TestClientImplementsTheInterface covers the compile-time promise the package
// makes: the unexported client is what DialContext returns, so it must satisfy
// the exported connection interface including the embedded grpc one.
func TestClientImplementsTheInterface(t *testing.T) {
	var _ ClientConnInterface = (*client)(nil)
	var _ grpc.ClientConnInterface = (*client)(nil)
	var _ io.Closer = (*client)(nil)
}

// TestInvokeReportsAPlainFailureAsUnknown covers the error path: an error that
// carries no status is reported as Unknown instead of being swallowed.
func TestInvokeReportsAPlainFailureAsUnknown(t *testing.T) {
	rt := &fakeClientConn{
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

// TestNewStreamDelegatesToThePickedTransport covers the stream path: ctx, desc,
// method and options reach the selected transport unchanged.
func TestNewStreamDelegatesToThePickedTransport(t *testing.T) {
	called := false
	var sawMethod string
	rt := &fakeClientConn{
		newStream: func(_ context.Context, desc *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
			called = true
			sawMethod = method
			if desc.ServerStreams {
				t.Error("the transport saw a server-streaming descriptor")
			}
			return nil, nil
		},
	}
	c := &client{Picker: &fakePicker{rt: rt}}

	if _, err := c.NewStream(context.Background(), &grpc.StreamDesc{}, "/m"); err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	if !called {
		t.Error("NewStream did not reach the picked transport")
	}
	if sawMethod != "/m" {
		t.Errorf("transport saw %q, want /m", sawMethod)
	}
}

// TestNewStreamReportsAPickFailure covers the pick before the stream exists.
func TestNewStreamReportsAPickFailure(t *testing.T) {
	c := &client{Picker: &fakePicker{err: status.Unavailable.Err()}}
	if _, err := c.NewStream(context.Background(), &grpc.StreamDesc{}, "/m"); status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable", status.Code(err))
	}
}

// TestDialContextReportsAResolveFailure covers the endpoint check: an endpoint
// with no host fails before a connection is made.
func TestDialContextReportsAResolveFailure(t *testing.T) {
	if _, err := DialContext(context.Background(), ""); err == nil {
		t.Fatal("DialContext succeeded for an endpoint with no host")
	}
}

// TestDialContextAppliesOptionsBeforeDialing covers the option loop that runs
// before the balancer is built: the option is applied even when the endpoint has
// nothing listening, because dialing is left to the picker.
func TestDialContextAppliesOptionsBeforeDialing(t *testing.T) {
	applied := false
	cc, err := DialContext(context.Background(), freeAddr(t), func(c *client) { applied = true })
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer func() { _ = cc.Close() }()
	if !applied {
		t.Error("DialContext skipped its options")
	}
}

// TestDialServesEcho covers the background-context wrapper against a real
// listener.
func TestDialServesEcho(t *testing.T) {
	s := NewServer()
	s.RegisterService(&api.EchoService_ServiceDesc, &echoImpl{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr := freeAddr(t)
	errs := make(chan error, 1)
	go func() { errs <- s.ListenAndServe(ctx, addr) }()
	waitForPort(t, addr)

	cli, err := Dial(addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	var resp api.EchoResponse
	if err := cli.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "dial"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "dial!" {
		t.Errorf("reply = %q, want dial!", resp.Message)
	}

	cancel()
	select {
	case err := <-errs:
		if err != nil {
			t.Errorf("ListenAndServe = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ListenAndServe did not return after cancel")
	}
}
