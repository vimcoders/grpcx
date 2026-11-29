package transport

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// TestDefaultServerOptionsCarryTheDefaults covers the starting point of every
// server: the transport defaults, a descriptor that is always non-nil so dispatch
// can range over it, and a registry holding exactly the built-in entry.
func TestDefaultServerOptionsCarryTheDefaults(t *testing.T) {
	so := DefaultServerOptions()
	if so.desc == nil {
		t.Fatal("desc is nil: dispatch would dereference it")
	}
	if so.imp != nil {
		t.Errorf("imp = %v, want nil until a service is registered", so.imp)
	}
	if len(so.registeredCodecs) != 1 {
		t.Fatalf("registry holds %d entries, want the built-in one", len(so.registeredCodecs))
	}
	if got := so.registeredCodecs[0].Name(); got != encoding.Name {
		t.Errorf("entry Name = %q, want %q", got, encoding.Name)
	}
	if _, ok := so.registeredCodecs[0].(*defaultCodec); !ok {
		t.Errorf("entry is %T, want *defaultCodec with batching off", so.registeredCodecs[0])
	}
}

// TestDefaultServerOptionsForwardThroughTheUnaryInterceptor covers the default
// interceptor: it calls the handler and passes its reply and error through
// untouched, so a server with no interceptor configured behaves as if there were
// none.
func TestDefaultServerOptionsForwardThroughTheUnaryInterceptor(t *testing.T) {
	so := DefaultServerOptions()
	reply, err := so.unaryInt(context.Background(), "req", &grpc.UnaryServerInfo{},
		func(context.Context, any) (any, error) { return "reply", nil })
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if reply != "reply" {
		t.Errorf("reply = %v, want the handler's", reply)
	}
}

// TestDefaultServerOptionsAppendTheBuiltInEntryLast covers the registry order:
// caller entries go in as their options run, and the built-in one is appended
// after, so a caller that registers a codec named encoding.Name is shadowed by
// the built-in entry only for a header naming the same subtype.
func TestDefaultServerOptionsAppendTheBuiltInEntryLast(t *testing.T) {
	so := DefaultServerOptions(
		WithServerCodec(&byteCodec{name: "custom"}),
		WithServerBufSize(1024),
	)
	if len(so.registeredCodecs) != 2 {
		t.Fatalf("registry holds %d entries, want the caller's and the built-in one", len(so.registeredCodecs))
	}
	if got := so.registeredCodecs[0].Name(); got != "custom" {
		t.Errorf("first entry Name = %q, want custom", got)
	}
	last := so.registeredCodecs[1]
	if got := last.Name(); got != encoding.Name {
		t.Errorf("last entry Name = %q, want %q", got, encoding.Name)
	}
	if _, ok := last.(*emptyCodec); !ok {
		t.Errorf("last entry is %T, want *emptyCodec once batching is on", last)
	}
}

// TestPackageRegisterServiceIgnoresNil covers the option form: a nil descriptor
// or implementation leaves whatever was registered before in place, so a second
// registration only replaces the fields it actually names.
func TestPackageRegisterServiceIgnoresNil(t *testing.T) {
	so := serverOptions(RegisterService(echoService(), "impl"))
	if so.imp != "impl" {
		t.Errorf("imp = %v, want impl", so.imp)
	}
	RegisterService(nil, nil)(so)
	if so.desc == nil || so.desc.ServiceName != "api.EchoService" {
		t.Errorf("desc = %v, want the earlier registration kept", so.desc)
	}
	if so.imp != "impl" {
		t.Errorf("imp = %v, want the earlier registration kept", so.imp)
	}
	RegisterService(nil, "other")(so)
	if so.imp != "other" {
		t.Errorf("imp = %v, want other", so.imp)
	}
}

// TestWithServerBufSizeDropsANegativeValue covers the one option that refuses
// input: a negative threshold is dropped, so it never reaches WithBufSize and the
// built-in entry stays a pooled defaultCodec.
func TestWithServerBufSizeDropsANegativeValue(t *testing.T) {
	so := DefaultServerOptions(WithServerBufSize(-1))
	if so.bufsize != 0 {
		t.Errorf("bufsize = %d, want 0: a negative value is dropped", so.bufsize)
	}
	if _, ok := so.registeredCodecs[0].(*defaultCodec); !ok {
		t.Errorf("entry is %T, want *defaultCodec", so.registeredCodecs[0])
	}

	so = DefaultServerOptions(WithServerBufSize(1024))
	if so.bufsize != 1024 {
		t.Errorf("bufsize = %d, want 1024", so.bufsize)
	}
	if _, ok := so.registeredCodecs[0].(*emptyCodec); !ok {
		t.Errorf("entry is %T, want *emptyCodec", so.registeredCodecs[0])
	}
}

// TestWithServerTimeoutFallsBackOnZero covers the fallback deadline: zero means
// "use defaultTimeout", applied when the option runs rather than at use time.
func TestWithServerTimeoutFallsBackOnZero(t *testing.T) {
	so := DefaultServerOptions(WithServerTimeout(0))
	if so.timeout != defaultTimeout {
		t.Errorf("timeout = %v, want %v", so.timeout, defaultTimeout)
	}
	so = DefaultServerOptions(WithServerTimeout(250 * time.Millisecond))
	if so.timeout != 250*time.Millisecond {
		t.Errorf("timeout = %v, want 250ms", so.timeout)
	}
}

// TestHandleReturnsCanceledForACanceledContext covers the shutdown path: the
// context is checked before every call, so canceling it ends the connection loop
// with Canceled instead of reading another frame.
func TestHandleReturnsCanceledForACanceledContext(t *testing.T) {
	so := serverOptions(RegisterService(echoService(), "impl"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	if err := so.Handle(ctx, local); statusCode(err) != codes.Canceled {
		t.Errorf("code = %v, want Canceled (err = %v)", statusCode(err), err)
	}
}

// TestInterceptorDispatchesTheMatchingMethod covers the happy path of one
// connection: the header's method is found in the table, the handler runs, and
// the reply header echoes the request's stream and subtype.
func TestInterceptorDispatchesTheMatchingMethod(t *testing.T) {
	p := api.EchoService_Echo_FullMethodName
	so := serverOptions(RegisterService(echoService(), echoHandler))
	ch, err := dispatch(t, so, requestHeader(p, 7), protoPayload(t, &api.EchoRequest{Message: "hi"}))
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	h := replyHeader(t, ch)
	if codes.Code(h.Code) != codes.OK {
		t.Fatalf("reply code = %v, want OK (desc %q)", codes.Code(h.Code), h.Desc)
	}
	if h.StreamID != 7 || h.EncodingName != encoding.Name {
		t.Errorf("reply header = %+v, want the request's stream and subtype", h)
	}
	var resp api.EchoResponse
	if err := (&defaultCodec{}).Unmarshal(newCountedBuffer(ch.sentCalls()[0][1]), &resp); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply body = %q, want hi!", resp.Message)
	}
}

// TestInterceptorAnswersAnUnknownMethod covers the miss: the method path is
// echoed back in the description so the caller can see what the server did not
// have.
func TestInterceptorAnswersAnUnknownMethod(t *testing.T) {
	so := serverOptions(RegisterService(echoService(), echoHandler))
	ch, err := dispatch(t, so, requestHeader("/api.EchoService/Missing", 3), newCountedBuffer([]byte{0x01}))
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	h := replyHeader(t, ch)
	if codes.Code(h.Code) != codes.Unimplemented {
		t.Errorf("reply code = %v, want Unimplemented", codes.Code(h.Code))
	}
	if h.Desc != "/api.EchoService/Missing" {
		t.Errorf("reply desc = %q, want the method the caller asked for", h.Desc)
	}
	if len(ch.sentCalls()[0][1]) != 0 {
		t.Errorf("reply body = %x, want an empty message", ch.sentCalls()[0][1])
	}
}

// TestInterceptorReportsAHandlerError covers a handler that fails: the status
// carries the handler's code and message, and the caller still gets a reply
// frame, so the connection survives the failure.
func TestInterceptorReportsAHandlerError(t *testing.T) {
	failing := func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		return nil, status.Error(codes.FailedPrecondition, "nope")
	}
	p := api.EchoService_Echo_FullMethodName
	so := serverOptions(RegisterService(serviceDesc("api.EchoService", "Echo", failing), "impl"))
	ch, err := dispatch(t, so, requestHeader(p, 4), newCountedBuffer(nil))
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	h := replyHeader(t, ch)
	if codes.Code(h.Code) != codes.FailedPrecondition {
		t.Errorf("reply code = %v, want FailedPrecondition", codes.Code(h.Code))
	}
	if h.Desc != "nope" {
		t.Errorf("reply desc = %q, want the handler's message", h.Desc)
	}
}

// TestInterceptorReportsAHandlerPanic covers the recover reaching the caller: a
// panicking handler becomes a reply frame with Internal, and the connection is
// kept for the next call.
func TestInterceptorReportsAHandlerPanic(t *testing.T) {
	panicking := func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		panic("boom")
	}
	p := api.EchoService_Echo_FullMethodName
	so := serverOptions(RegisterService(serviceDesc("api.EchoService", "Echo", panicking), "impl"))
	ch, err := dispatch(t, so, requestHeader(p, 5), newCountedBuffer(nil))
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	h := replyHeader(t, ch)
	if codes.Code(h.Code) != codes.Internal {
		t.Errorf("reply code = %v, want Internal", codes.Code(h.Code))
	}
	if h.Desc != "recover: boom" {
		t.Errorf("reply desc = %q, want recover: boom", h.Desc)
	}
}

// TestInterceptorEndsTheConnectionForAnUnknownSubtype pins the current behaviour
// on a request naming a subtype the server does not have: the handler fails
// first, then the error frame cannot be encoded either, because the reply header
// still carries that unregistered name. send writes nothing, interceptor returns
// the error, and Handle ends the connection with no frame on the wire — the
// caller waits for its read deadline instead of being told.
func TestInterceptorEndsTheConnectionForAnUnknownSubtype(t *testing.T) {
	so := serverOptions(RegisterService(echoService(), echoHandler))
	p := api.EchoService_Echo_FullMethodName
	header := &api.CallOptions{FullMethodName: p, StreamID: 8, EncodingName: "nope"}
	ch, err := dispatch(t, so, header, protoPayload(t, &api.EchoRequest{Message: "hi"}))
	if statusCode(err) != codes.Unimplemented {
		t.Errorf("interceptor code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
	if got := len(ch.sentCalls()); got != 0 {
		t.Errorf("Send was called %d times, want 0: no error frame reaches the caller", got)
	}
}

// TestInterceptorEndsTheConnectionForAHandlerReturningNil pins the current
// behaviour for a handler that reports success without a reply: send asks the
// built-in codec to encode nil, which it refuses, so the call fails with
// Unimplemented and no frame is written.
func TestInterceptorEndsTheConnectionForAHandlerReturningNil(t *testing.T) {
	nilReply := func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		return nil, nil
	}
	p := api.EchoService_Echo_FullMethodName
	so := serverOptions(RegisterService(serviceDesc("api.EchoService", "Echo", nilReply), "impl"))
	ch, err := dispatch(t, so, requestHeader(p, 9), newCountedBuffer(nil))
	if statusCode(err) != codes.Unimplemented {
		t.Errorf("interceptor code = %v, want the marshal refusal (err = %v)", statusCode(err), err)
	}
	if got := len(ch.sentCalls()); got != 0 {
		t.Errorf("Send was called %d times, want 0", got)
	}
}

// TestInterceptorReportsDeadlineExceededForASlowHandler covers the timeout
// surfacing as a status: the handler is given a deadline from the header, runs
// past it, and the caller reads DeadlineExceeded.
func TestInterceptorReportsDeadlineExceededForASlowHandler(t *testing.T) {
	slow := func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		time.Sleep(60 * time.Millisecond)
		return &api.EchoResponse{Message: "late"}, nil
	}
	p := api.EchoService_Echo_FullMethodName
	so := serverOptions(RegisterService(serviceDesc("api.EchoService", "Echo", slow), "impl"))
	header := requestHeader(p, 10)
	header.Timeout = 20
	ch, err := dispatch(t, so, header, newCountedBuffer(nil))
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	h := replyHeader(t, ch)
	if codes.Code(h.Code) != codes.DeadlineExceeded {
		t.Errorf("reply code = %v, want DeadlineExceeded", codes.Code(h.Code))
	}
}

// TestInterceptorRejectsMalformedMetadata covers a header whose metadata cannot
// be parsed: the call fails before the handler runs and the caller gets
// InvalidArgument.
func TestInterceptorRejectsMalformedMetadata(t *testing.T) {
	p := api.EchoService_Echo_FullMethodName
	so := serverOptions(RegisterService(echoService(), echoHandler))
	header := requestHeader(p, 11)
	header.Metadatas = []string{"k"}
	ch, err := dispatch(t, so, header, newCountedBuffer(nil))
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	h := replyHeader(t, ch)
	if codes.Code(h.Code) != codes.InvalidArgument {
		t.Errorf("reply code = %v, want InvalidArgument", codes.Code(h.Code))
	}
}

// TestInterceptorKeepsTheRequestedSubtypeForTheReply covers a registered
// non-built-in subtype: the request body decodes through it and the reply header
// announces it again, so both sides agree on one wire format.
func TestInterceptorKeepsTheRequestedSubtypeForTheReply(t *testing.T) {
	o := DefaultServerOptions(RegisterService(echoService(), echoHandler), WithServerCodec(&byteCodec{name: "custom", marshal: []byte{0x04}}))
	p := api.EchoService_Echo_FullMethodName
	header := &api.CallOptions{FullMethodName: p, StreamID: 12, EncodingName: "custom"}
	ch, err := dispatch(t, &o, header, newCountedBuffer([]byte{0x01}))
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	h := replyHeader(t, ch)
	if h.EncodingName != "custom" {
		t.Errorf("reply header EncodingName = %q, want the request's subtype", h.EncodingName)
	}
	if got := ch.sentCalls()[0][1]; len(got) != 1 || got[0] != 0x04 {
		t.Errorf("reply body = %x, want the custom codec's bytes", got)
	}
}

// TestInterceptorReportsAHeaderDecodeError covers a header frame the codec cannot
// read: the connection ends with the decode error, and no reply is attempted.
func TestInterceptorReportsAHeaderDecodeError(t *testing.T) {
	so := serverOptions(RegisterService(echoService(), echoHandler))
	ch := newFakeChannel(newCountedBuffer([]byte{0xff}))
	if err := so.interceptor(context.Background(), ch, &fixedCodec{name: encoding.Name, err: status.Internal.Err()}); statusCode(err) != codes.Internal {
		t.Errorf("code = %v, want Internal (err = %v)", statusCode(err), err)
	}
	if got := len(ch.sentCalls()); got != 0 {
		t.Errorf("Send was called %d times, want 0", got)
	}
}

// TestInterceptorReportsAPayloadReadError covers a connection that breaks between
// the header and the body: nothing is dispatched and the error ends the
// connection.
func TestInterceptorReportsAPayloadReadError(t *testing.T) {
	so := serverOptions(RegisterService(echoService(), echoHandler))
	p := api.EchoService_Echo_FullMethodName
	ch := newFakeChannel(headerPayload(t, requestHeader(p, 13)))
	ch.failRecv(status.Unavailable.Err())
	if err := so.interceptor(context.Background(), ch, so.defaultCodec()); statusCode(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable (err = %v)", statusCode(err), err)
	}
	if got := len(ch.sentCalls()); got != 0 {
		t.Errorf("Send was called %d times, want 0", got)
	}
}

// TestInterceptorFreesThePayloadOnce covers the ownership rule on the server
// side: interceptor reads the body frame, so it frees it after the handler
// returns, and the handler never does.
func TestInterceptorFreesThePayloadOnce(t *testing.T) {
	payload := newCountedBuffer(mustProto(t, &api.EchoRequest{Message: "hi"}))
	p := api.EchoService_Echo_FullMethodName
	so := serverOptions(RegisterService(echoService(), echoHandler))
	ch := newFakeChannel(headerPayload(t, requestHeader(p, 14)), payload)
	if err := so.interceptor(context.Background(), ch, so.defaultCodec()); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if payload.frees != 1 {
		t.Errorf("payload freed %d times, want 1", payload.frees)
	}
}

// TestInterceptorDefaultsAnUnnamedSubtype covers a request header that names no
// subtype: the body decodes through the built-in entry, and the reply header
// explicitly advertises encoding.Name after the interceptor applies the default.
func TestInterceptorDefaultsAnUnnamedSubtype(t *testing.T) {
	p := api.EchoService_Echo_FullMethodName
	so := serverOptions(RegisterService(echoService(), echoHandler))
	header := &api.CallOptions{FullMethodName: p, StreamID: 15}
	ch, err := dispatch(t, so, header, protoPayload(t, &api.EchoRequest{Message: "hi"}))
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	h := replyHeader(t, ch)
	if h.EncodingName != encoding.Name {
		t.Errorf("reply header EncodingName = %q, want %q", h.EncodingName, encoding.Name)
	}
	var resp api.EchoResponse
	if err := (&defaultCodec{}).Unmarshal(newCountedBuffer(ch.sentCalls()[0][1]), &resp); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply body = %q, want hi!", resp.Message)
	}
}

// TestUnaryServerInterceptorWrapsTheHandler covers the configured interceptor: it
// runs around the service handler, so a server that sets one can observe or
// replace every call.
func TestUnaryServerInterceptorWrapsTheHandler(t *testing.T) {
	called := false
	// The generated code is what hands the interceptor to the service handler, so
	// the fixture plays that part: it decodes the request and calls unaryInt.
	wrapping := func(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
		var req api.EchoRequest
		if err := dec(&req); err != nil {
			return nil, err
		}
		handler := func(_ context.Context, in any) (any, error) {
			return &api.EchoResponse{Message: in.(*api.EchoRequest).Message + "!"}, nil
		}
		return interceptor(ctx, &req, &grpc.UnaryServerInfo{Server: srv, FullMethod: api.EchoService_Echo_FullMethodName}, handler)
	}
	so := serverOptions(
		RegisterService(serviceDesc("api.EchoService", "Echo", wrapping), "impl"),
		UnaryServerInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			called = true
			return handler(ctx, req)
		}),
	)
	p := api.EchoService_Echo_FullMethodName
	ch, err := dispatch(t, so, requestHeader(p, 16), protoPayload(t, &api.EchoRequest{Message: "hi"}))
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if !called {
		t.Error("the configured interceptor did not run")
	}
	if got := replyHeader(t, ch); codes.Code(got.Code) != codes.OK {
		t.Errorf("reply code = %v, want OK", codes.Code(got.Code))
	}
}

// TestWithServerReadTimeoutStoresTheValue covers the connection deadline option:
// the value lands on the shared transport options, which Handle copies into the
// channel of every accepted connection.
func TestWithServerReadTimeoutStoresTheValue(t *testing.T) {
	so := DefaultServerOptions(WithServerReadTimeout(3 * time.Second))
	if so.readTimeout != 3*time.Second {
		t.Errorf("readTimeout = %v, want 3s", so.readTimeout)
	}
	if so = DefaultServerOptions(WithServerReadTimeout(0)); so.readTimeout != defaultReadTimeout {
		t.Errorf("readTimeout = %v, want %v", so.readTimeout, defaultReadTimeout)
	}
}

// TestWithServerWriteTimeoutStoresTheValue covers the write deadline option.
func TestWithServerWriteTimeoutStoresTheValue(t *testing.T) {
	so := DefaultServerOptions(WithServerWriteTimeout(2 * time.Second))
	if so.writeTimeout != 2*time.Second {
		t.Errorf("writeTimeout = %v, want 2s", so.writeTimeout)
	}
	if so = DefaultServerOptions(WithServerWriteTimeout(0)); so.writeTimeout != defaultWriteTimeout {
		t.Errorf("writeTimeout = %v, want %v", so.writeTimeout, defaultWriteTimeout)
	}
}

// TestMethodRegisterServiceReplacesTheEarlierOne covers the method form of the
// option, which the package-level RegisterService mirrors: a later registration
// replaces the fields it names, because dispatch walks a single descriptor.
func TestMethodRegisterServiceReplacesTheEarlierOne(t *testing.T) {
	so := serverOptions()
	so.RegisterService(echoService(), "first")
	if so.desc.ServiceName != "api.EchoService" || so.imp != "first" {
		t.Fatalf("desc = %v, imp = %v, want the first registration", so.desc, so.imp)
	}
	so.RegisterService(serviceDesc("api.Other", "Call", echoHandler), "second")
	if so.desc.ServiceName != "api.Other" {
		t.Errorf("desc = %v, want the later registration", so.desc)
	}
	if so.imp != "second" {
		t.Errorf("imp = %v, want second", so.imp)
	}
	so.RegisterService(nil, nil)
	if so.desc.ServiceName != "api.Other" || so.imp != "second" {
		t.Errorf("desc = %v, imp = %v, want nil arguments ignored", so.desc, so.imp)
	}
}

// TestHandleServesOneCallOverAPipe covers the connection loop against a real
// net.Conn: the peer writes one request, the server answers, and the loop stays
// up for the next call.
func TestHandleServesOneCallOverAPipe(t *testing.T) {
	so := serverOptions(RegisterService(echoService(), echoHandler))
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- so.Handle(ctx, local) }()

	p := api.EchoService_Echo_FullMethodName
	header := &api.CallOptions{FullMethodName: p, StreamID: 21, EncodingName: encoding.Name}
	hp, err := proto.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	if err := writeFrameErr(peer, hp); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if err := writeFrameErr(peer, mustProto(t, &api.EchoRequest{Message: "hi"})); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	h := decodeHeader(t, readFrame(t, peer))
	if codes.Code(h.Code) != codes.OK || h.StreamID != 21 {
		t.Fatalf("reply header = %+v, want OK on stream 21", h)
	}
	var resp api.EchoResponse
	if err := proto.Unmarshal(readFrame(t, peer), &resp); err != nil {
		t.Fatalf("decode reply body: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply body = %q, want hi!", resp.Message)
	}

	// A second call proves the loop did not exit after the first.
	if err := writeFrameErr(peer, hp); err != nil {
		t.Fatalf("second header: %v", err)
	}
	if err := writeFrameErr(peer, mustProto(t, &api.EchoRequest{Message: "again"})); err != nil {
		t.Fatalf("second payload: %v", err)
	}
	if got := decodeHeader(t, readFrame(t, peer)); got.StreamID != 21 {
		t.Fatalf("second reply header = %+v, want stream 21", got)
	}
	if body := readFrame(t, peer); len(body) == 0 {
		t.Fatal("second reply body is empty")
	}

	// A peer that hangs up ends the loop with the read error it caused: the
	// context check runs between calls, and a connection break lands inside one.
	_ = peer.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Handle ended with no error after the peer went away")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Handle did not exit after the peer went away")
	}
}
