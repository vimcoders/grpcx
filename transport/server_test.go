package transport

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// serviceDesc builds a one-method service the dispatcher can resolve, so a test
// can drive a handler that fails or panics without changing the echo service.
func serviceDesc(service, method string, h grpc.MethodHandler) *grpc.ServiceDesc {
	return &grpc.ServiceDesc{
		ServiceName: service,
		Methods: []grpc.MethodDesc{{
			MethodName: method,
			Handler:    h,
		}},
	}
}

// dispatch runs one request through ServerOptions.interceptor over a
// fakeChannel: the header frame first, then the request payload.
func dispatch(t *testing.T, so ServerOptions, header *api.CallOptions, payload any) (*fakeChannel, []byte) {
	t.Helper()
	ch := &fakeChannel{}
	ch.recver.frames = []Buffer{headerFrame(t, header), payloadFrame(t, payload)}
	if err := so.interceptor(context.Background(), ch); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	frames := ch.sent()
	if len(frames) != 2 {
		t.Fatalf("sent %d frames, want a header and a payload", len(frames))
	}
	return ch, frames[1]
}

// replyHeader decodes the header frame one handler answered with.
func replyHeader(t *testing.T, frame []byte) *api.CallOptions {
	t.Helper()
	var header api.CallOptions
	if err := encoding.Unmarshal(frame, &header); err != nil {
		t.Fatalf("reply header decode: %v", err)
	}
	return &header
}

// TestInterceptorDispatchesRegisteredMethod covers the dispatch table: the request
// reaches the registered handler and its reply goes back over the same stream id.
func TestInterceptorDispatchesRegisteredMethod(t *testing.T) {
	so := serverOptions(echoService(&echoImpl{}))
	ch, payload := dispatch(t, so, &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		StreamID:       11,
	}, &api.EchoRequest{Message: "hi"})

	header := replyHeader(t, ch.sent()[0])
	if codes.Code(header.Code) != codes.OK {
		t.Errorf("code = %v, want OK", codes.Code(header.Code))
	}
	if header.StreamID != 11 {
		t.Errorf("StreamID = %d, want the request's 11", header.StreamID)
	}
	var resp api.EchoResponse
	if err := encoding.Unmarshal(payload, &resp); err != nil {
		t.Fatalf("reply decode: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}
}

// TestInterceptorReportsHandlerError covers a handler that returns a status: the
// reply header carries that code and the bare message, not the error's
// "rpc error: ..." rendering.
func TestInterceptorReportsHandlerError(t *testing.T) {
	boom := status.Error(codes.NotFound, "no such message")
	desc := serviceDesc("api.EchoService", "Echo", func(any, context.Context, func(any) error, grpc.UnaryServerInterceptor) (any, error) {
		return nil, boom
	})
	so := serverOptions(RegisterService(desc, nil))
	ch, _ := dispatch(t, so, &api.CallOptions{
		FullMethodName: "/api.EchoService/Echo",
		StreamID:       2,
	}, &api.Empty{})

	header := replyHeader(t, ch.sent()[0])
	if codes.Code(header.Code) != codes.NotFound {
		t.Errorf("code = %v, want NotFound", codes.Code(header.Code))
	}
	if header.Desc != "no such message" {
		t.Errorf("Desc = %q, want the bare message", header.Desc)
	}
}

// TestInterceptorRecoversPanics covers a handler that panics: the connection
// survives, and the caller gets Internal naming the panic.
func TestInterceptorRecoversPanics(t *testing.T) {
	desc := serviceDesc("api.EchoService", "Echo", func(any, context.Context, func(any) error, grpc.UnaryServerInterceptor) (any, error) {
		panic("boom")
	})
	so := serverOptions(RegisterService(desc, nil))
	ch, _ := dispatch(t, so, &api.CallOptions{
		FullMethodName: "/api.EchoService/Echo",
		StreamID:       3,
	}, &api.Empty{})

	header := replyHeader(t, ch.sent()[0])
	if codes.Code(header.Code) != codes.Internal {
		t.Errorf("code = %v, want Internal", codes.Code(header.Code))
	}
	if got := header.Desc; got != "recover: boom" {
		t.Errorf("Desc = %q, want the recovered panic", got)
	}
}

// TestInterceptorReportsDeadline covers a handler that outlives the header timeout
// but still answers as if it had finished: the reply reports DeadlineExceeded
// instead of the OK the handler claimed, because the caller is no longer there.
func TestInterceptorReportsDeadline(t *testing.T) {
	desc := serviceDesc("api.EchoService", "Echo", func(_ any, ctx context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		<-ctx.Done()
		return nil, nil
	})
	so := serverOptions(RegisterService(desc, nil))
	ch, _ := dispatch(t, so, &api.CallOptions{
		FullMethodName: "/api.EchoService/Echo",
		Timeout:        5,
		StreamID:       4,
	}, &api.Empty{})

	header := replyHeader(t, ch.sent()[0])
	if codes.Code(header.Code) != codes.DeadlineExceeded {
		t.Errorf("code = %v, want DeadlineExceeded", codes.Code(header.Code))
	}
}

// TestInterceptorAppliesTheHeaderTimeout covers the deadline the handler sees: a
// header timeout wins over the server option, because the caller asked for it.
func TestInterceptorAppliesTheHeaderTimeout(t *testing.T) {
	var got time.Duration
	desc := serviceDesc("api.EchoService", "Echo", func(_ any, ctx context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			return nil, status.Error(codes.Internal, "no deadline")
		}
		got = time.Until(dl)
		return &api.Empty{}, nil
	})
	so := serverOptions(RegisterService(desc, nil), WithServerTimeout(time.Minute))
	ch, _ := dispatch(t, so, &api.CallOptions{
		FullMethodName: "/api.EchoService/Echo",
		Timeout:        50,
		StreamID:       5,
	}, &api.Empty{})

	if header := replyHeader(t, ch.sent()[0]); codes.Code(header.Code) != codes.OK {
		t.Fatalf("code = %v, want OK", codes.Code(header.Code))
	}
	if got > 100*time.Millisecond {
		t.Errorf("handler deadline is %v away, want the header's 50ms", got)
	}
}

// TestInterceptorAppliesTheServerTimeoutWhenTheHeaderNamesNone covers the fallback:
// a header without a timeout inherits the server option, clamped to the ceiling, so
// a handler that returns after it still answers DeadlineExceeded.
func TestInterceptorAppliesTheServerTimeoutWhenTheHeaderNamesNone(t *testing.T) {
	desc := serviceDesc("api.EchoService", "Echo", func(_ any, ctx context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		<-ctx.Done()
		return nil, nil
	})
	so := serverOptions(RegisterService(desc, nil), WithServerTimeout(5*time.Millisecond))
	ch, _ := dispatch(t, so, &api.CallOptions{
		FullMethodName: "/api.EchoService/Echo",
		StreamID:       6,
	}, &api.Empty{})

	header := replyHeader(t, ch.sent()[0])
	if codes.Code(header.Code) != codes.DeadlineExceeded {
		t.Errorf("code = %v, want DeadlineExceeded", codes.Code(header.Code))
	}
}

// TestInterceptorAnswersUnknownMethod covers an unknown name: the request payload is
// still read so the connection stays aligned, and the reply reports Unimplemented
// naming the requested method.
func TestInterceptorAnswersUnknownMethod(t *testing.T) {
	so := serverOptions(echoService(&echoImpl{}))
	ch, _ := dispatch(t, so, &api.CallOptions{
		FullMethodName: "/nope/X",
		StreamID:       7,
	}, &api.EchoRequest{Message: "a"})

	header := replyHeader(t, ch.sent()[0])
	if codes.Code(header.Code) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", codes.Code(header.Code))
	}
	if header.Desc != "/nope/X" {
		t.Errorf("Desc = %q, want the requested method", header.Desc)
	}
}

// TestInterceptorRejectsAnUnknownContentSubtype covers the miss: a header naming a
// subtype the registry does not hold fails the dispatch with Unimplemented instead
// of falling back to the built-in codec, so a peer can never make the server decode
// a body with a wire format it did not negotiate. The error ends the connection,
// which is why the code is checked rather than a reply frame.
func TestInterceptorRejectsAnUnknownContentSubtype(t *testing.T) {
	so := serverOptions(echoService(&echoImpl{}))
	ch := &fakeChannel{}
	ch.recver.frames = []Buffer{
		headerFrame(t, &api.CallOptions{
			FullMethodName: api.EchoService_Echo_FullMethodName,
			Encoding:       "json",
			StreamID:       8,
		}),
		payloadFrame(t, &api.EchoRequest{Message: "a"}),
	}

	err := so.interceptor(context.Background(), ch)
	if got := status.Code(err); got != codes.Unimplemented {
		t.Fatalf("code = %v, want Unimplemented (err = %v)", got, err)
	}
	if got := len(ch.sent()); got != 0 {
		t.Errorf("sent %d frames, want none on a subtype miss", got)
	}
}

// TestInterceptorRejectsOddMetadata covers malformed metadata: the call is answered
// with InvalidArgument and the connection stays up, because it is the request that
// was wrong, not the frame stream.
func TestInterceptorRejectsOddMetadata(t *testing.T) {
	so := serverOptions(echoService(&echoImpl{}))
	ch, _ := dispatch(t, so, &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		Metadatas:      []string{"odd"},
		StreamID:       9,
	}, &api.EchoRequest{Message: "a"})

	header := replyHeader(t, ch.sent()[0])
	if codes.Code(header.Code) != codes.InvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", codes.Code(header.Code))
	}
}

// TestInterceptorKeepsAlignmentAcrossCalls covers two requests in a row: a rejected
// one does not leave the next frame misaligned.
func TestInterceptorKeepsAlignmentAcrossCalls(t *testing.T) {
	so := serverOptions(echoService(&echoImpl{}))
	ch := &fakeChannel{}
	ch.recver.frames = []Buffer{
		headerFrame(t, &api.CallOptions{FullMethodName: "/nope/X", StreamID: 1}),
		payloadFrame(t, &api.EchoRequest{Message: "a"}),
		headerFrame(t, &api.CallOptions{FullMethodName: api.EchoService_Echo_FullMethodName, StreamID: 2}),
		payloadFrame(t, &api.EchoRequest{Message: "b"}),
	}
	for i := range 2 {
		if err := so.interceptor(context.Background(), ch); err != nil {
			t.Fatalf("interceptor %d: %v", i, err)
		}
	}
	if got := ch.recver.remaining(); got != 0 {
		t.Errorf("%d frames left, want none", got)
	}
	frames := ch.sent()
	if len(frames) != 4 {
		t.Fatalf("sent %d frames, want 4", len(frames))
	}
	var second api.EchoResponse
	if err := encoding.Unmarshal(frames[3], &second); err != nil {
		t.Fatalf("second reply decode: %v", err)
	}
	if second.Message != "b!" {
		t.Errorf("second reply = %q, want b!", second.Message)
	}
}

// TestServerRegisterServiceReplacesTheEarlierOne covers the single-service rule: a
// later registration replaces the descriptor and the implementation, because the
// dispatch table holds one service.
func TestServerRegisterServiceReplacesTheEarlierOne(t *testing.T) {
	so := serverOptions(RegisterService(&api.EchoService_ServiceDesc, &echoImpl{}))
	desc := serviceDesc("other.Service", "Call", func(any, context.Context, func(any) error, grpc.UnaryServerInterceptor) (any, error) {
		return &api.Empty{}, nil
	})
	so.RegisterService(desc, &echoImpl{})
	if so.desc.ServiceName != "other.Service" {
		t.Errorf("ServiceName = %q, want the later registration", so.desc.ServiceName)
	}
}

// TestHandleServesEchoOverPipe covers the full stack on a real connection: a client
// dials a pipe, the server dispatches, and the reply comes back.
func TestHandleServesEchoOverPipe(t *testing.T) {
	cli, _, _ := startPipeServer(t, echoService(&echoImpl{}))
	var resp api.EchoResponse
	if err := cli.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}
}

// TestHandleServesRepeatedCalls covers the frame alignment of a real connection:
// several calls share one connection without stepping on each other's frames.
func TestHandleServesRepeatedCalls(t *testing.T) {
	cli, _, _ := startPipeServer(t, echoService(&echoImpl{}))
	for i := range 3 {
		var resp api.EchoResponse
		if err := cli.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
			t.Fatalf("Invoke %d: %v", i, err)
		}
		if resp.Message != "hi!" {
			t.Errorf("reply %d = %q, want hi!", i, resp.Message)
		}
	}
}

// TestHandleSurvivesAKeepalivePing covers the header Ping puts on the wire:
// RoundTrip is called with no CallOption at all, so the subtype can only come from
// RoundTrip itself. The server answers Unimplemented for the method-less header, and
// the connection has to stay up for the next real call.
func TestHandleSurvivesAKeepalivePing(t *testing.T) {
	cli, _, handleErr := startPipeServer(t, echoService(&echoImpl{}))
	for i := range 2 {
		if err := cli.Ping(context.Background()); err != nil {
			t.Fatalf("Ping %d: %v", i, err)
		}
	}
	var resp api.EchoResponse
	if err := cli.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke after ping: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}
	select {
	case err := <-handleErr:
		t.Fatalf("server closed the connection: %v", err)
	default:
	}
}

// TestHandleRejectsOddMetadataAndKeepsServing drives malformed metadata through a
// real connection: the client gets InvalidArgument, no panic escapes the server, and
// the same connection still serves the next request.
func TestHandleRejectsOddMetadataAndKeepsServing(t *testing.T) {
	cli, _, _ := startPipeServer(t, echoService(&echoImpl{}))
	payload := mustMarshal(t, &api.EchoRequest{Message: "bad"})
	_, err := cli.RoundTrip(context.Background(), payload, &CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		Metadatas:      []string{"odd"},
	})
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Fatalf("RoundTrip code = %v, want InvalidArgument (err = %v)", got, err)
	}

	var resp api.EchoResponse
	if err := cli.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke after malformed metadata: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}
}

// jsonCodec is a real, non-proto wire format: it names itself json and moves bytes
// through protojson, so a custom content-subtype round trip can be checked without a
// stand-in that ignores its input.
type jsonCodec struct{}

// Name implements encoding.Codec.
func (jsonCodec) Name() string { return "json" }

// Marshal implements encoding.Codec.
func (jsonCodec) Marshal(v any) ([]byte, error) {
	m, ok := v.(proto.Message)
	if !ok {
		return nil, status.Unimplemented.Err()
	}
	return protojson.Marshal(m)
}

// Unmarshal implements encoding.Codec.
func (jsonCodec) Unmarshal(b []byte, v any) error {
	m, ok := v.(proto.Message)
	if !ok {
		return status.Unimplemented.Err()
	}
	return protojson.Unmarshal(b, m)
}

// TestInterceptorReplyKeepsTheRequestSubtype covers the negotiation: a request that
// names a registered subtype is decoded with that entry, and the reply goes back
// under the same subtype, so the peer decodes it with the codec it chose.
func TestInterceptorReplyKeepsTheRequestSubtype(t *testing.T) {
	var seen string
	desc := serviceDesc(api.EchoService_ServiceDesc.ServiceName, "Echo", func(_ any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		var in api.EchoRequest
		if err := dec(&in); err != nil {
			return nil, err
		}
		seen = in.Message
		return &api.EchoResponse{Message: in.Message + "!"}, nil
	})
	so := serverOptions(RegisterService(desc, nil))
	so.RegisterCodec(jsonCodec{})

	body, err := jsonCodec{}.Marshal(&api.EchoRequest{Message: "hi"})
	if err != nil {
		t.Fatalf("encode request: %v", err)
	}
	ch := &fakeChannel{}
	ch.recver.frames = []Buffer{
		headerFrame(t, &api.CallOptions{
			FullMethodName: api.EchoService_Echo_FullMethodName,
			Encoding:       "json",
			StreamID:       12,
		}),
		pooledPayload(body),
	}
	if err := so.interceptor(context.Background(), ch); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	frames := ch.sent()
	if len(frames) != 2 {
		t.Fatalf("sent %d frames, want a header and a payload", len(frames))
	}
	if seen != "hi" {
		t.Errorf("handler saw %q, want hi decoded through json", seen)
	}
	header := replyHeader(t, frames[0])
	if header.Encoding != "json" {
		t.Errorf("reply subtype = %q, want json", header.Encoding)
	}
	var resp api.EchoResponse
	if err := (jsonCodec{}).Unmarshal(frames[1], &resp); err != nil {
		t.Fatalf("decode reply as json: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}
}

// TestInterceptorFallsBackToTheBuiltInSubtype covers a header that names no
// content-subtype: the request decodes through the built-in entry, and because the
// reply falls back the same way, a caller that left the field empty still gets an
// answer it can read.
func TestInterceptorFallsBackToTheBuiltInSubtype(t *testing.T) {
	header := mustMarshal(t, &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		StreamID:       13,
	})
	so := serverOptions(echoService(&echoImpl{}))
	ch := &fakeChannel{}
	ch.recver.frames = []Buffer{
		pooledPayload(header),
		payloadFrame(t, &api.EchoRequest{Message: "hi"}),
	}
	if err := so.interceptor(context.Background(), ch); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	frames := ch.sent()
	if len(frames) != 2 {
		t.Fatalf("sent %d frames, want a header and a payload", len(frames))
	}
	if got := codes.Code(replyHeader(t, frames[0]).Code); got != codes.OK {
		t.Fatalf("code = %v, want OK", got)
	}
	var resp api.EchoResponse
	if err := encoding.Unmarshal(frames[1], &resp); err != nil {
		t.Fatalf("reply decode: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}
}

// TestHandleStopsOnCancel covers the server loop: a canceled context ends Handle and
// closes its channel.
func TestHandleStopsOnCancel(t *testing.T) {
	so := serverOptions(echoService(&echoImpl{}))
	cliConn, srvConn := net.Pipe()
	t.Cleanup(func() { _ = cliConn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() { errs <- so.Handle(ctx, srvConn) }()
	cancel()

	select {
	case err := <-errs:
		if status.Code(err) != codes.Canceled {
			t.Errorf("code = %v, want Canceled", status.Code(err))
		}
	case <-time.After(time.Second):
		t.Fatal("Handle did not return after cancel")
	}
}
