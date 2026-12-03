package transport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// streamHeader folds a stream's retained call options into a header. The result
// is a pointer because api.CallOptions must not be copied.
func streamHeader(t *testing.T, s *clientStream) *api.CallOptions {
	t.Helper()
	return applyTo(t, s.CallOption)
}

// TestDialContextInvokesEcho covers the whole TCP path: dial, unary invoke, reply
// decode and close.
func TestDialContextInvokesEcho(t *testing.T) {
	addr := startTestServer(t, newServerOptions())
	rt := dialTestClient(t, addr)

	var resp api.EchoResponse
	if err := rt.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "tcp"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "tcp!" {
		t.Errorf("reply = %q, want tcp!", resp.Message)
	}
}

// TestInvokeReportsAHandlerStatus covers a service error: its code and message
// survive the round trip.
func TestInvokeReportsAHandlerStatus(t *testing.T) {
	so := newServerOptions()
	so.imp = &testEcho{echo: func(context.Context, *api.EchoRequest) (*api.EchoResponse, error) {
		return nil, status.Error(codes.PermissionDenied, "not yours")
	}}
	addr := startTestServer(t, so)
	rt := dialTestClient(t, addr)

	err := rt.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "x"}, &api.EchoResponse{})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("code = %v, want PermissionDenied", status.Code(err))
	}
	if got := status.Convert(err).Message(); got != "not yours" {
		t.Errorf("message = %q, want not yours", got)
	}
}

// TestInvokeReportsAnUnknownMethod covers the dispatcher fallback as the caller
// sees it.
func TestInvokeReportsAnUnknownMethod(t *testing.T) {
	addr := startTestServer(t, newServerOptions())
	rt := dialTestClient(t, addr)

	err := rt.Invoke(context.Background(), "/api.EchoService/Nope", &api.EchoRequest{Message: "x"}, &api.EchoResponse{})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
}

// TestInvokePassesContextMetadata covers the request header: metadata attached to
// the context reaches the server handler. The handler runs on the server's
// goroutine, so it hands the observation back over a channel instead of writing
// a captured variable.
func TestInvokePassesContextMetadata(t *testing.T) {
	type observation struct {
		value string
		ok    bool
	}
	seen := make(chan observation, 1)
	so := newServerOptions()
	so.imp = &testEcho{echo: func(ctx context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
		value, ok := metadata.GetMetadataValue(ctx, "tenant")
		seen <- observation{value: value, ok: ok}
		return &api.EchoResponse{Message: req.Message}, nil
	}}
	addr := startTestServer(t, so)
	rt := dialTestClient(t, addr)

	ctx := metadata.WithMetadata(context.Background(), metadata.MD{"tenant": "acme"})
	if err := rt.Invoke(ctx, api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "x"}, &api.EchoResponse{}); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	got := <-seen
	if !got.ok || got.value != "acme" {
		t.Errorf("server saw (%q, %v), want acme", got.value, got.ok)
	}
}

// TestInvokeRefusesAnUnencodableRequest covers the marshal step: a value that is
// not a proto message fails before a stream is allocated.
func TestInvokeRefusesAnUnencodableRequest(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	err := c.Invoke(context.Background(), "/m", "not a message", &api.EchoResponse{})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
}

// TestRoundTripForwardsFramedBytes covers the framed path: the caller's bytes go
// on the wire as the body and the reply payload comes back to be freed.
func TestRoundTripForwardsFramedBytes(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	body := marshalProto(t, &api.EchoRequest{Message: "framed"})

	buf, err := c.RoundTrip(context.Background(), body, &CallOptions{FullMethodName: api.EchoService_Echo_FullMethodName})
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer buf.Free()
	var resp api.EchoResponse
	if err := decodeProtoFrame(t, buf.ReadOnlyData(), &resp); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if resp.Message != "framed!" {
		t.Errorf("reply = %q, want framed!", resp.Message)
	}
}

// TestRoundTripReportsAStatusWithoutABuffer covers a non-OK reply: the buffer is
// freed inside the call and the caller only sees the status error.
func TestRoundTripReportsAStatusWithoutABuffer(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	buf, err := c.RoundTrip(context.Background(), []byte("ignored"), &CallOptions{FullMethodName: "/api.EchoService/Nope"})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
	if buf != nil {
		t.Errorf("RoundTrip returned a buffer with an error: %v", buf.ReadOnlyData())
	}
}

// TestPingUsesTheConnection covers the health check: the built-in dispatcher
// answers Unimplemented, which counts as alive.
func TestPingUsesTheConnection(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	if err := c.Ping(context.Background()); err != nil {
		t.Errorf("Ping: %v", err)
	}
}

// TestPingReportsAClosedTransport covers the failure path: a closed client
// allocates no stream and reports Unavailable.
func TestPingReportsAClosedTransport(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := c.Ping(context.Background()); status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable", status.Code(err))
	}
}

// TestNewStreamRejectsServerStreaming covers the unsupported descriptor shape.
func TestNewStreamRejectsServerStreaming(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	_, err := c.NewStream(context.Background(), &grpc.StreamDesc{ServerStreams: true}, "/m")
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
}

// TestNewStreamSendsAndReadsAStatus covers the non-server-streaming path: the
// request goes out on an even id and the server's Unimplemented reply reaches
// RecvMsg.
func TestNewStreamSendsAndReadsAStatus(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	s, err := c.NewStream(context.Background(), &grpc.StreamDesc{ServerStreams: false}, "/api.EchoService/Nope")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	defer func() { _ = s.CloseSend() }()

	if err := s.SendMsg(&api.EchoRequest{Message: "stream"}); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	var resp api.EchoResponse
	if err := s.RecvMsg(&resp); status.Code(err) != codes.Unimplemented {
		t.Errorf("RecvMsg code = %v, want Unimplemented", status.Code(err))
	}
}

// TestCreateUnaryAllocatesOddIDs covers id allocation: unary calls take 1, 3, …
// and streams take 2, 4, … from independent sequences.
func TestCreateUnaryAllocatesOddIDs(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	s1, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	defer func() { _ = s1.CloseSend() }()
	s2, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	defer func() { _ = s2.CloseSend() }()
	if got := streamHeader(t, s1).StreamID; got != 1 {
		t.Errorf("first unary id = %d, want 1", got)
	}
	if got := streamHeader(t, s2).StreamID; got != 3 {
		t.Errorf("second unary id = %d, want 3", got)
	}

	s, err := c.createStream(context.Background())
	if err != nil {
		t.Fatalf("createStream: %v", err)
	}
	defer func() { _ = s.Close() }()
	if got := streamHeader(t, s).StreamID; got != 2 {
		t.Errorf("first stream id = %d, want 2", got)
	}
}

// TestCreateUnaryCarriesTheCallerDeadline covers the header timeout: the caller's
// deadline is written in milliseconds and also bounds the stream context.
func TestCreateUnaryCarriesTheCallerDeadline(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	s, err := c.createUnary(ctx)
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	defer func() { _ = s.CloseSend() }()

	header := streamHeader(t, s)
	if header.Timeout <= 0 || header.Timeout > 500 {
		t.Errorf("header timeout = %d ms, want (0, 500]", header.Timeout)
	}
	deadline, ok := s.ctx.Deadline()
	if !ok {
		t.Fatal("the stream context has no deadline")
	}
	if remaining := time.Until(deadline); remaining <= 0 || remaining > 500*time.Millisecond {
		t.Errorf("stream deadline = %s away, want (0, 500ms]", remaining)
	}
}

// TestCreateStreamAddsNoReadTimeout covers the difference from createUnary: the
// stream context carries only the caller's deadline.
func TestCreateStreamAddsNoReadTimeout(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	s, err := c.createStream(ctx)
	if err != nil {
		t.Fatalf("createStream: %v", err)
	}
	defer func() { _ = s.Close() }()

	if header := streamHeader(t, s); header.Timeout != 0 {
		t.Errorf("header timeout = %d, want 0", header.Timeout)
	}
	deadline, ok := s.ctx.Deadline()
	if !ok {
		t.Fatal("the stream context has no deadline")
	}
	if remaining := time.Until(deadline); remaining > 100*time.Millisecond {
		t.Errorf("stream deadline = %s away, want at most the caller's 100ms", remaining)
	}
}

// TestMaxStreamsCapsTheTable covers the shared budget: one occupied slot refuses
// the next call until it is released.
func TestMaxStreamsCapsTheTable(t *testing.T) {
	c := newInProcClient(t, newServerOptions(), WithMaxStreams(1))
	s1, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("first createUnary: %v", err)
	}
	if _, err := c.createUnary(context.Background()); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("second code = %v, want ResourceExhausted", status.Code(err))
	}
	_ = s1.CloseSend()

	s2, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary after release: %v", err)
	}
	_ = s2.CloseSend()
}

// TestCloseRefusesNewCallsAndCancelsLiveStreams covers teardown: Close cancels
// live calls, zeroes the limit and is idempotent.
func TestCloseRefusesNewCallsAndCancelsLiveStreams(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	s, err := c.createStream(context.Background())
	if err != nil {
		t.Fatalf("createStream: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-s.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel the live stream")
	}
	if _, err := c.createUnary(context.Background()); status.Code(err) != codes.Unavailable {
		t.Errorf("createUnary code = %v, want Unavailable", status.Code(err))
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestStreamTableLookupAndDelete covers the two table helpers.
func TestStreamTableLookupAndDelete(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	s, err := c.createStream(context.Background())
	if err != nil {
		t.Fatalf("createStream: %v", err)
	}
	id := streamHeader(t, s).StreamID
	if got := c.getStream(id); got != s {
		t.Errorf("getStream(%d) = %v, want the stream", id, got)
	}
	c.deleteStream(id)
	if got := c.getStream(id); got != nil {
		t.Errorf("getStream(%d) = %v after delete, want nil", id, got)
	}
	if got := c.getStream(99); got != nil {
		t.Errorf("getStream(99) = %v, want nil", got)
	}
	_ = s.Close()
}

// TestDialContextReportsADialFailure covers the dial error.
func TestDialContextReportsADialFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := DialContext(ctx, "127.0.0.1:1"); err == nil {
		t.Fatal("DialContext succeeded with a canceled context")
	}
}

// TestClientImplementsRoundTripper covers the interface the package promises.
func TestClientImplementsRoundTripper(t *testing.T) {
	var _ RoundTripper = (*client)(nil)
}

// TestInvokeReportsAPlainFailureAsUnknown covers an error with no status: the
// caller still sees a code.
func TestInvokeReportsAPlainFailureAsUnknown(t *testing.T) {
	so := newServerOptions()
	so.imp = &testEcho{echo: func(context.Context, *api.EchoRequest) (*api.EchoResponse, error) {
		return nil, errors.New("plain failure")
	}}
	addr := startTestServer(t, so)
	rt := dialTestClient(t, addr)

	err := rt.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "x"}, &api.EchoResponse{})
	if status.Code(err) != codes.Unknown {
		t.Errorf("code = %v, want Unknown", status.Code(err))
	}
}

// TestCreateUnaryUsesTheTransportCodec covers the default subtype stamped on the
// header.
func TestCreateUnaryUsesTheTransportCodec(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	s, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	defer func() { _ = s.CloseSend() }()
	if got := streamHeader(t, s).EncodingName; got != encoding.Name {
		t.Errorf("EncodingName = %q, want %q", got, encoding.Name)
	}
}

// TestCreateUnaryPassesMetadata covers the context metadata appended to the
// request header.
func TestCreateUnaryPassesMetadata(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	ctx := metadata.WithMetadata(context.Background(), metadata.MD{"tenant": "acme"})
	s, err := c.createUnary(ctx)
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	defer func() { _ = s.CloseSend() }()
	if got := streamHeader(t, s).Metadatas; len(got) != 2 || got[0] != "tenant" || got[1] != "acme" {
		t.Errorf("Metadatas = %v, want tenant/acme", got)
	}
}

// TestCreateUnaryRefusesAnOccupiedID covers the wrap guard: an id whose slot is
// still live is refused rather than overwritten.
func TestCreateUnaryRefusesAnOccupiedID(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	c.Lock()
	c.streams[1] = &clientStream{}
	c.unaryID = 1
	c.Unlock()

	if _, err := c.createUnary(context.Background()); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("code = %v, want ResourceExhausted", status.Code(err))
	}
}

// TestCreateStreamRefusesAnOccupiedID covers the same guard on the even sequence.
func TestCreateStreamRefusesAnOccupiedID(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	c.Lock()
	c.streams[2] = &clientStream{}
	c.streamID = 2
	c.Unlock()

	if _, err := c.createStream(context.Background()); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("code = %v, want ResourceExhausted", status.Code(err))
	}
}

// TestCreateStreamSharesTheBudget covers the shared cap: a unary call and a
// stream draw from the same maxStreams budget.
func TestCreateStreamSharesTheBudget(t *testing.T) {
	c := newInProcClient(t, newServerOptions(), WithMaxStreams(1))
	s, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	defer func() { _ = s.CloseSend() }()
	if _, err := c.createStream(context.Background()); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("code = %v, want ResourceExhausted", status.Code(err))
	}
}

// TestCreateStreamRefusesAfterClose covers the closed marker.
func TestCreateStreamRefusesAfterClose(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.createStream(context.Background()); status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable", status.Code(err))
	}
}

// TestClientHandleStopsOnCancel covers the receive loop's own exit.
func TestClientHandleStopsOnCancel(t *testing.T) {
	out := &recordSender{}
	c := &client{
		SendCloser: out,
		Options:    withBuiltinCodec(),
		streams:    make(map[uint32]AwakeCloser),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Handle(ctx, &sliceRecver{}); status.Code(err) != codes.Canceled {
		t.Errorf("code = %v, want Canceled", status.Code(err))
	}
	if out.closed != 1 {
		t.Errorf("Handle closed the connection %d times, want 1", out.closed)
	}
}

// TestClientHandleReportsAMissingCodec covers a registry without the built-in
// entry: the loop stops before reading a frame.
func TestClientHandleReportsAMissingCodec(t *testing.T) {
	out := &recordSender{}
	c := &client{
		SendCloser: out,
		Options:    DefaultOptions(),
		streams:    make(map[uint32]AwakeCloser),
	}
	if err := c.Handle(context.Background(), &sliceRecver{}); status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
}

// TestClientInterceptorDropsAnUnknownStream covers a reply for an id this
// transport never allocated: the payload is consumed and freed so the next frame
// stays aligned.
func TestClientInterceptorDropsAnUnknownStream(t *testing.T) {
	c := &client{streams: make(map[uint32]AwakeCloser)}
	payload := &trackedBuffer{data: []byte("orphan")}
	recv := &sliceRecver{bufs: []Buffer{
		&trackedBuffer{data: marshalProto(t, &api.CallOptions{StreamID: 77, EncodingName: encoding.Name})},
		payload,
	}}

	if err := c.interceptor(context.Background(), recv, &defaultCodec{}); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if !payload.freed {
		t.Error("the orphan payload was not freed")
	}
	if len(recv.bufs) != 0 {
		t.Errorf("%d frames left unread, want 0", len(recv.bufs))
	}
}

// TestRoundTripRefusesAMissingCodec covers the registry check before allocation.
func TestRoundTripRefusesAMissingCodec(t *testing.T) {
	c := &client{Options: DefaultOptions(), SendCloser: &recordSender{}, streams: make(map[uint32]AwakeCloser)}
	buf, err := c.RoundTrip(context.Background(), nil)
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
	if buf != nil {
		t.Error("RoundTrip returned a buffer with an error")
	}
}

// TestRoundTripRefusesAfterClose covers the allocation failure.
func TestRoundTripRefusesAfterClose(t *testing.T) {
	c := newInProcClient(t, newServerOptions())
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	buf, err := c.RoundTrip(context.Background(), nil)
	if status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable", status.Code(err))
	}
	if buf != nil {
		t.Error("RoundTrip returned a buffer with an error")
	}
}

// TestInvokeRefusesAMissingCodec covers the marshal lookup.
func TestInvokeRefusesAMissingCodec(t *testing.T) {
	c := &client{Options: DefaultOptions(), SendCloser: &recordSender{}, streams: make(map[uint32]AwakeCloser)}
	err := c.Invoke(context.Background(), "/m", &api.EchoRequest{Message: "x"}, &api.EchoResponse{})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
}

// TestDialWrapsDialContext covers the background-context wrapper.
func TestDialWrapsDialContext(t *testing.T) {
	addr := startTestServer(t, newServerOptions())
	rt, err := Dial(addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = rt.Close() }()

	var resp api.EchoResponse
	if err := rt.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "dial"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "dial!" {
		t.Errorf("reply = %q, want dial!", resp.Message)
	}
}
