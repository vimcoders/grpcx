package transport

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// echoService is the implementation the dispatch tests register: it answers the
// echo method the generated descriptor carries. It embeds the generated stub so
// the method table's type assertion accepts it.
type echoService struct {
	api.UnimplementedEchoServiceServer
}

// Echo implements the method the descriptor points at.
func (echoService) Echo(_ context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
	return &api.EchoResponse{Message: req.Message + "!"}, nil
}

// startServer binds a loopback listener, serves every accepted connection with so
// and returns the address a test can dial.
func startServer(t *testing.T, so ServerOptions) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { _ = so.Handle(ctx, c) })
		}
	}()

	t.Cleanup(func() {
		cancel()
		_ = l.Close()
		wg.Wait()
	})
	return l.Addr().String()
}

// dialPlain returns a channel on a fresh connection to addr, so a test can write
// a header it builds itself instead of the one RoundTrip would build.
func dialPlain(t *testing.T, addr string) *channel {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	ch := newChannel(c)
	t.Cleanup(func() { _ = ch.Close() })
	return ch
}

// echoServiceOptions returns the options a server needs to answer Echo, with the
// codec registry the dial path installs.
func echoServiceOptions(opts ...ServerOption) ServerOptions {
	return DefaultServerOptions(append([]ServerOption{RegisterService(&api.EchoService_ServiceDesc, echoService{})}, opts...)...)
}

// TestHandleServesARegisteredMethod covers the whole serving path: a real
// listener, the built-in dispatcher and one unary reply.
func TestHandleServesARegisteredMethod(t *testing.T) {
	addr := startServer(t, echoServiceOptions())
	c, err := DialContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	var resp api.EchoResponse
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}
}

// TestHandleAnswersEveryCallOnOneConnection covers the loop: the dispatcher reads
// one call after another off the same connection instead of stopping after the
// first.
func TestHandleAnswersEveryCallOnOneConnection(t *testing.T) {
	addr := startServer(t, echoServiceOptions())
	c, err := DialContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	for i := range 2 {
		var resp api.EchoResponse
		if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
			t.Fatalf("Invoke #%d: %v", i+1, err)
		}
		if resp.Message != "hi!" {
			t.Errorf("reply #%d = %q, want hi!", i+1, resp.Message)
		}
	}
}

// TestHandleReportsAnUnknownMethod covers the miss: a method the descriptor does
// not carry is answered with Unimplemented and the requested path, so a caller can
// tell which call went unanswered.
func TestHandleReportsAnUnknownMethod(t *testing.T) {
	addr := startServer(t, echoServiceOptions())
	c, err := DialContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	const method = "/api.EchoService/Missing"
	err = c.Invoke(context.Background(), method, &api.EchoRequest{}, &api.EchoResponse{})
	if err == nil {
		t.Fatal("Invoke succeeded on an unknown method")
	}
	if code := status.Code(err); code != codes.Unimplemented {
		t.Errorf("error code = %v, want Unimplemented", code)
	}
	if msg := status.Convert(err).Message(); msg != method {
		t.Errorf("error message = %q, want the requested path %q", msg, method)
	}
}

// TestHandleReportsAStreamMethod covers the descriptor side: grpcx serves no
// streams, so a name that only exists in Streams is not found in Methods and
// falls through to Unimplemented.
func TestHandleReportsAStreamMethod(t *testing.T) {
	desc := api.EchoService_ServiceDesc
	desc.Streams = []grpc.StreamDesc{{StreamName: "Watch", ServerStreams: true}}
	addr := startServer(t, DefaultServerOptions(RegisterService(&desc, echoService{})))

	c, err := DialContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	err = c.Invoke(context.Background(), "/api.EchoService/Watch", &api.EchoRequest{}, &api.EchoResponse{})
	if err == nil {
		t.Fatal("Invoke served a stream method")
	}
	if code := status.Code(err); code != codes.Unimplemented {
		t.Errorf("error code = %v, want Unimplemented", code)
	}
}

// TestHandleMapsAHandlerError covers the status the dispatcher writes: a handler
// error keeps its code and its message in the reply header.
func TestHandleMapsAHandlerError(t *testing.T) {
	addr := startServer(t, DefaultServerOptions(RegisterService(&api.EchoService_ServiceDesc, failingService{})))
	c, err := DialContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	err = c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{}, &api.EchoResponse{})
	if err == nil {
		t.Fatal("Invoke succeeded on a failing handler")
	}
	if code := status.Code(err); code != codes.PermissionDenied {
		t.Errorf("error code = %v, want PermissionDenied", code)
	}
	if msg := status.Convert(err).Message(); msg != "denied" {
		t.Errorf("error message = %q, want denied", msg)
	}
}

// failingService refuses every call with a status of its own.
type failingService struct {
	api.UnimplementedEchoServiceServer
}

// Echo returns the failure the test asserts on.
func (failingService) Echo(context.Context, *api.EchoRequest) (*api.EchoResponse, error) {
	return nil, status.Error(codes.PermissionDenied, "denied")
}

// TestHandleRecoversAPanic covers the recover: a handler that panics is answered
// with codes.Internal instead of taking the connection down.
func TestHandleRecoversAPanic(t *testing.T) {
	addr := startServer(t, DefaultServerOptions(RegisterService(&api.EchoService_ServiceDesc, panickingService{})))
	c, err := DialContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	err = c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{}, &api.EchoResponse{})
	if err == nil {
		t.Fatal("Invoke succeeded on a panicking handler")
	}
	if code := status.Code(err); code != codes.Internal {
		t.Errorf("error code = %v, want Internal", code)
	}
	if msg := status.Convert(err).Message(); len(msg) < len("recover: ") || msg[:len("recover: ")] != "recover: " {
		t.Errorf("error message = %q, want a recover description", msg)
	}
}

// panickingService panics on every call.
type panickingService struct {
	api.UnimplementedEchoServiceServer
}

// Echo panics, which the handler recovers.
func (panickingService) Echo(context.Context, *api.EchoRequest) (*api.EchoResponse, error) {
	panic("boom")
}

// TestHandleReportsAMissingSubtype covers the request codec rule: a header that
// names no content-subtype resolves to nothing in the registry, so the call is
// refused with Unimplemented — the reply still goes out, because only the reply
// side substitutes encoding.Name.
func TestHandleReportsAMissingSubtype(t *testing.T) {
	addr := startServer(t, echoServiceOptions())
	ch := dialPlain(t, addr)

	req := &api.CallOptions{StreamID: 2, FullMethodName: api.EchoService_Echo_FullMethodName}
	body, err := (&defaultCodec{}).Marshal(&api.EchoRequest{Message: "hi"})
	if err != nil {
		t.Fatalf("encode the request: %v", err)
	}
	defer body.Free()
	if err := ch.Send(headerBytes(t, req), body.ReadOnlyData()); err != nil {
		t.Fatalf("Send: %v", err)
	}

	reply := readHeader(t, ch)
	if code := codes.Code(reply.Code); code != codes.Unimplemented {
		t.Errorf("reply code = %v, want Unimplemented", code)
	}
	if reply.StreamID != req.StreamID {
		t.Errorf("reply stream id = %d, want %d", reply.StreamID, req.StreamID)
	}
	if reply.EncodingName != encoding.Name {
		t.Errorf("reply subtype = %q, want %q", reply.EncodingName, encoding.Name)
	}
}

// TestHandleEndsTheConnectionOnAnUnknownSubtype covers the reply encode: when the
// body codec the request named is not in the registry, the error travels back to
// Handle and the connection ends without a status the caller can read.
func TestHandleEndsTheConnectionOnAnUnknownSubtype(t *testing.T) {
	addr := startServer(t, echoServiceOptions())
	ch := dialPlain(t, addr)

	req := &api.CallOptions{StreamID: 4, FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: "unknown"}
	body, err := (&defaultCodec{}).Marshal(&api.EchoRequest{Message: "hi"})
	if err != nil {
		t.Fatalf("encode the request: %v", err)
	}
	defer body.Free()
	if err := ch.Send(headerBytes(t, req), body.ReadOnlyData()); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if _, err := ch.Recv(); err == nil {
		t.Fatal("the server answered a request naming an unregistered subtype")
	}
}

// TestHandleReportsMalformedMetadata covers the metadata guard: pairs that do not
// pair up are answered with InvalidArgument instead of reaching the handler.
func TestHandleReportsMalformedMetadata(t *testing.T) {
	addr := startServer(t, echoServiceOptions())
	c, err := DialContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	b, err := c.RoundTrip(context.Background(), nil, &CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		Metadatas:      []string{"lonely"},
	})
	if err == nil {
		b.Free()
		t.Fatal("the server accepted one metadata key with no value")
	}
	if code := status.Code(err); code != codes.InvalidArgument {
		t.Errorf("error code = %v, want InvalidArgument", code)
	}
}

// TestUnaryServerInterceptorSeesTheCall covers the option: the interceptor runs
// around every call and can see the method the dispatcher resolved.
func TestUnaryServerInterceptorSeesTheCall(t *testing.T) {
	var seen []string
	var mu sync.Mutex
	interceptor := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		mu.Lock()
		seen = append(seen, info.FullMethod)
		mu.Unlock()
		return handler(ctx, req)
	}
	addr := startServer(t, echoServiceOptions(UnaryServerInterceptor(interceptor)))

	c, err := DialContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	var resp api.EchoResponse
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != api.EchoService_Echo_FullMethodName {
		t.Errorf("interceptor saw %v, want the echo method once", seen)
	}
}

// TestServerTimeoutsReachTheOptions covers the two deadline options: they write
// the channel deadlines Handle arms on every accepted connection.
func TestServerTimeoutsReachTheOptions(t *testing.T) {
	so := DefaultServerOptions(WithServerReadTimeout(2*time.Second), WithServerWriteTimeout(time.Second))

	if got := so.readTimeout; got != 2*time.Second {
		t.Errorf("readTimeout = %v, want 2s", got)
	}
	if got := so.writeTimeout; got != time.Second {
		t.Errorf("writeTimeout = %v, want 1s", got)
	}
}

// TestRegisterServiceReplacesTheEarlierService covers the single-slot descriptor:
// the second registration is what the dispatcher serves, so the first service
// stops answering.
func TestRegisterServiceReplacesTheEarlierService(t *testing.T) {
	first := DefaultServerOptions(RegisterService(&api.EchoService_ServiceDesc, failingService{}))
	RegisterService(&api.EchoService_ServiceDesc, echoService{})(&first)

	addr := startServer(t, first)
	c, err := DialContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	var resp api.EchoResponse
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi! from the second service", resp.Message)
	}
}

// TestRegisterServiceIgnoresNilArguments covers the guard: nil arguments keep
// whatever was registered before, so a conditional registration never wipes a
// working service.
func TestRegisterServiceIgnoresNilArguments(t *testing.T) {
	so := echoServiceOptions()
	RegisterService(nil, nil)(&so)

	if got := so.desc; got != &api.EchoService_ServiceDesc {
		t.Errorf("desc after a nil registration = %p, want the echo descriptor", got)
	}
	if got := so.imp; got != (echoService{}) {
		t.Errorf("implementation after a nil registration = %v, want the echo service", got)
	}
}

// TestRegisterServiceMethodReplacesTheDescriptor covers the method-form
// registration a Server promotes: it writes the same two fields.
func TestRegisterServiceMethodReplacesTheDescriptor(t *testing.T) {
	so := DefaultServerOptions()
	so.RegisterService(&api.EchoService_ServiceDesc, echoService{})

	if got := so.desc; got != &api.EchoService_ServiceDesc {
		t.Errorf("desc = %p, want the echo descriptor", got)
	}
	if got := so.imp; got != (echoService{}) {
		t.Errorf("implementation = %v, want the echo service", got)
	}
}

// TestWithServerCodecResolvesTheRequestSubtype covers the option: a request that
// names a registered subtype is decoded with that entry, which is the only way a
// non-protobuf body reaches a handler. The entry is registered under its own name
// rather than encoding.Name. A caller entry claiming encoding.Name would also
// handle request and reply headers, so it must be compatible with api.CallOptions.
func TestWithServerCodecResolvesTheRequestSubtype(t *testing.T) {
	codec := &upperCodec{}
	addr := startServer(t, echoServiceOptions(WithServerCodec(codec)))
	ch := dialPlain(t, addr)
	req := &api.CallOptions{StreamID: 6, FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: "TEST-Upper"}
	if err := ch.Send(headerBytes(t, req), []byte("body")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	// Reading the reply is what proves the server finished the call, so the
	// counter cannot be read before the decode happened. The reply header stays
	// protobuf, so it parses whatever the body codec was.
	reply := readHeader(t, ch)
	if code := codes.Code(reply.Code); code != codes.OK {
		t.Errorf("reply code = %v, want OK: the stub decodes anything", code)
	}
	if got := codec.unmarshals.Load(); got == 0 {
		t.Error("the registered entry was never consulted")
	}
}

// TestDefaultUnaryHandlerReportsAnUnknownSubtype covers the handler boundary
// below the reply encoder: the lookup miss keeps its Unimplemented status and
// error text, the method handler is not called, and the payload stays owned by
// the dispatcher.
func TestDefaultUnaryHandlerReportsAnUnknownSubtype(t *testing.T) {
	so := echoServiceOptions()
	called := false
	d := &defaultUnaryHandler{
		Options: so.Options,
		Handler: func(any, context.Context, func(any) error, grpc.UnaryServerInterceptor) (any, error) {
			called = true
			return nil, nil
		},
	}
	payload := &countingBuffer{data: []byte("body")}

	reply, err := d.Handle(context.Background(), payload, &CallOptions{EncodingName: "missing"})
	if reply != nil {
		t.Errorf("reply = %v, want nil", reply)
	}
	if got := status.Code(err); got != codes.Unimplemented {
		t.Fatalf("error code = %v, want Unimplemented (err = %v)", got, err)
	}
	if got, want := status.Convert(err).Message(), status.Unimplemented.Err().Error(); got != want {
		t.Errorf("error message = %q, want the lookup error %q", got, want)
	}
	if called {
		t.Error("the method handler ran without a body codec")
	}
	if payload.freed != 0 {
		t.Errorf("Handle freed the payload %d times, want 0", payload.freed)
	}
}

// TestProtoNamedCodecHandlesHeadersOnBothSides proves the registry contract used
// by WithCodec and WithServerCodec: a caller entry under encoding.Name replaces
// the built-in codec for request and reply headers as well as message bodies.
func TestProtoNamedCodecHandlesHeadersOnBothSides(t *testing.T) {
	codec := &headerCountingCodec{Codec: encoding.GetCodec(encoding.Name)}
	addr := startServer(t, echoServiceOptions(WithServerCodec(codec)))
	c, err := DialContext(context.Background(), addr, WithCodec(codec))
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	var resp api.EchoResponse
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}
	if got := codec.marshals.Load(); got != 2 {
		t.Errorf("header marshals = %d, want request and reply", got)
	}
	if got := codec.unmarshals.Load(); got != 2 {
		t.Errorf("header unmarshals = %d, want request and reply", got)
	}
}

// TestHandleAppliesTheServerTimeout covers the fallback deadline: a handler that
// runs past the timeout it was granted reports DeadlineExceeded instead of a
// reply, so a caller never reads a result the server gave up on.
func TestHandleAppliesTheServerTimeout(t *testing.T) {
	addr := startServer(t, DefaultServerOptions(
		RegisterService(&api.EchoService_ServiceDesc, slowService{}),
		WithServerTimeout(20*time.Millisecond),
	))
	c, err := DialContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	var resp api.EchoResponse
	err = c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "slow"}, &resp)
	if err == nil {
		t.Fatal("Invoke accepted a reply past the server timeout")
	}
	if code := status.Code(err); code != codes.DeadlineExceeded {
		t.Errorf("error code = %v, want DeadlineExceeded", code)
	}
}

// slowService sleeps past any timeout a test grants it.
type slowService struct {
	api.UnimplementedEchoServiceServer
}

// Echo waits out its context, then returns a reply the dispatcher must refuse.
func (slowService) Echo(ctx context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
	<-ctx.Done()
	return &api.EchoResponse{Message: req.Message}, nil
}
