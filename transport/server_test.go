package transport

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// TestDefaultServerOptions covers the construction defaults: one empty service,
// pass-through interceptors, the transport defaults and the built-in codec
// appended last.
func TestDefaultServerOptions(t *testing.T) {
	so := DefaultServerOptions()
	if so.desc == nil {
		t.Error("desc is nil")
	}
	if so.imp != nil {
		t.Errorf("imp = %v, want nil before registration", so.imp)
	}
	if so.timeout != defaultTimeout || so.readTimeout != defaultReadTimeout || so.writeTimeout != defaultWriteTimeout {
		t.Errorf("timeouts = (%s, %s, %s), want the defaults", so.timeout, so.readTimeout, so.writeTimeout)
	}

	reply, err := so.unaryInt(context.Background(), "req", &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
		return "unary", nil
	})
	if err != nil || reply != "unary" {
		t.Errorf("default unary interceptor = (%v, %v), want (unary, nil)", reply, err)
	}
	if err := so.streamInt(nil, nil, &grpc.StreamServerInfo{}, func(any, grpc.ServerStream) error { return nil }); err != nil {
		t.Errorf("default stream interceptor: %v", err)
	}

	if _, err := so.GetCodec(encoding.Name); err != nil {
		t.Errorf("built-in codec: %v", err)
	}
}

// TestUnaryServerInterceptorOption covers the option: it lands on the field
// Handle copies into the dispatcher.
func TestUnaryServerInterceptorOption(t *testing.T) {
	called := false
	so := DefaultServerOptions(UnaryServerInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		called = true
		return handler(ctx, req)
	}))
	if _, err := so.unaryInt(context.Background(), "req", nil, func(context.Context, any) (any, error) { return nil, nil }); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if !called {
		t.Error("the stored interceptor never ran")
	}
}

// TestRegisterServiceOption covers the option form and its nil rule: nil
// arguments leave the previous registration alone.
func TestRegisterServiceOption(t *testing.T) {
	impl := &testEcho{}
	so := DefaultServerOptions(RegisterService(&api.EchoService_ServiceDesc, impl))
	if so.desc != &api.EchoService_ServiceDesc || so.imp != impl {
		t.Errorf("registration = (%v, %v), want the descriptor and implementation", so.desc, so.imp)
	}

	so = DefaultServerOptions(RegisterService(nil, nil))
	if so.desc == nil {
		t.Error("nil descriptor cleared the default descriptor")
	}
}

// TestServerCodecOption covers the per-server registry: a caller codec is
// wrapped, resolves by name, and comes before the built-in entry.
func TestServerCodecOption(t *testing.T) {
	so := DefaultServerOptions(WithServerCodec(stubEncodingCodec{
		name:    "json",
		marshal: func(any) ([]byte, error) { return []byte(`{"ok":true}`), nil },
	}))
	codec, err := so.GetCodec("json")
	if err != nil {
		t.Fatalf("GetCodec: %v", err)
	}
	if _, ok := codec.(*emptyCodec); !ok {
		t.Errorf("entry is %T, want *emptyCodec", codec)
	}
	buf, err := codec.Marshal(struct{}{})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if got := string(buf.ReadOnlyData()); got != `{"ok":true}` {
		t.Errorf("Marshal = %q, want the custom encoding", got)
	}
	buf.Free()
}

// TestServerTimeoutOptions covers the three server-side duration options.
func TestServerTimeoutOptions(t *testing.T) {
	so := DefaultServerOptions(
		WithServerReadTimeout(10*time.Millisecond),
		WithServerWriteTimeout(20*time.Millisecond),
		WithServerTimeout(30*time.Millisecond),
	)
	if so.readTimeout != 10*time.Millisecond || so.writeTimeout != 20*time.Millisecond || so.timeout != 30*time.Millisecond {
		t.Errorf("timeouts = (%s, %s, %s), want the configured values", so.readTimeout, so.writeTimeout, so.timeout)
	}

	so = DefaultServerOptions(
		WithServerReadTimeout(0),
		WithServerWriteTimeout(0),
		WithServerTimeout(0),
	)
	if so.readTimeout != defaultReadTimeout || so.writeTimeout != defaultWriteTimeout || so.timeout != defaultTimeout {
		t.Errorf("zero options = (%s, %s, %s), want the defaults", so.readTimeout, so.writeTimeout, so.timeout)
	}
}

// TestRegisterServiceMethodReplacesTheRegistration covers the promoted method:
// a server holds one service, so the later registration wins.
func TestRegisterServiceMethodReplacesTheRegistration(t *testing.T) {
	first, second := &testEcho{}, &testEcho{}
	so := DefaultServerOptions()
	so.RegisterService(&api.EchoService_ServiceDesc, first)
	so.RegisterService(&api.EchoService_ServiceDesc, second)
	if so.imp != second {
		t.Errorf("imp = %v, want the later registration", so.imp)
	}

	so.RegisterService(nil, nil)
	if so.imp != second {
		t.Errorf("nil registration replaced imp with %v", so.imp)
	}
}

// TestInterceptorDispatchesOneUnaryCall covers the dispatcher: a matching method
// runs the handler and the reply/header pair goes out through the sender.
func TestInterceptorDispatchesOneUnaryCall(t *testing.T) {
	out := &recordSender{}
	i := &interceptor{
		Codec:    &defaultCodec{},
		Options:  withBuiltinCodec(),
		Sender:   out,
		desc:     &api.EchoService_ServiceDesc,
		imp:      &testEcho{},
		unaryInt: nil,
	}
	recv := &sliceRecver{bufs: []Buffer{
		&trackedBuffer{data: marshalProto(t, &api.CallOptions{
			FullMethodName: api.EchoService_Echo_FullMethodName,
			StreamID:       9,
			EncodingName:   encoding.Name,
		})},
		&trackedBuffer{data: marshalProto(t, &api.EchoRequest{Message: "dispatch"})},
	}}

	if err := i.interceptor(context.Background(), recv); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if len(out.frames) != 2 {
		t.Fatalf("sent %d frames, want 2", len(out.frames))
	}
	header := headerFrame(t, out.frames[0])
	if header.Code != uint32(codes.OK) || header.StreamID != 9 {
		t.Errorf("reply header = %+v, want OK on stream 9", header)
	}
	var resp api.EchoResponse
	if err := decodeProtoFrame(t, out.frames[1], &resp); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if resp.Message != "dispatch!" {
		t.Errorf("reply = %q, want dispatch!", resp.Message)
	}
}

// TestInterceptorReportsAnUnknownMethod covers the fallback route: the payload is
// consumed and the caller sees Unimplemented.
func TestInterceptorReportsAnUnknownMethod(t *testing.T) {
	out := &recordSender{}
	i := &interceptor{
		Codec:   &defaultCodec{},
		Options: withBuiltinCodec(),
		Sender:  out,
		desc:    &api.EchoService_ServiceDesc,
		imp:     &testEcho{},
	}
	recv := &sliceRecver{bufs: []Buffer{
		&trackedBuffer{data: marshalProto(t, &api.CallOptions{
			FullMethodName: "/api.EchoService/Nope",
			StreamID:       3,
			EncodingName:   encoding.Name,
		})},
		&trackedBuffer{data: []byte("ignored")},
	}}

	if err := i.interceptor(context.Background(), recv); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	header := headerFrame(t, out.frames[0])
	if header.Code != uint32(codes.Unimplemented) || header.StreamID != 3 {
		t.Errorf("reply header = %+v, want Unimplemented on stream 3", header)
	}
}

// TestInterceptorReturnsAHeaderDecodeFailure covers a broken request header: the
// dispatcher stops and the error reaches Handle.
func TestInterceptorReturnsAHeaderDecodeFailure(t *testing.T) {
	boom := errors.New("header lost")
	i := &interceptor{Codec: &defaultCodec{}, Options: withBuiltinCodec(), Sender: &recordSender{}}
	if err := i.interceptor(context.Background(), &sliceRecver{err: boom}); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}

// TestInterceptorReportsABodyDecodeFailureAsUnknown covers a body that does not
// decode: the generated handler returns a plain error, so the reply carries
// Unknown rather than InvalidArgument.
func TestInterceptorReportsABodyDecodeFailureAsUnknown(t *testing.T) {
	out := &recordSender{}
	i := &interceptor{
		Codec:   &defaultCodec{},
		Options: withBuiltinCodec(),
		Sender:  out,
		desc:    &api.EchoService_ServiceDesc,
		imp:     &testEcho{},
	}
	recv := &sliceRecver{bufs: []Buffer{
		&trackedBuffer{data: marshalProto(t, &api.CallOptions{
			FullMethodName: api.EchoService_Echo_FullMethodName,
			StreamID:       3,
			EncodingName:   encoding.Name,
		})},
		&trackedBuffer{data: []byte{0xff, 0xff}},
	}}

	if err := i.interceptor(context.Background(), recv); err != nil {
		t.Fatalf("interceptor returned a Go error: %v", err)
	}
	header := headerFrame(t, out.frames[0])
	if header.Code != uint32(codes.Unknown) || header.Desc == "" {
		t.Errorf("reply header = %+v, want Unknown with a description", header)
	}
}

// TestInterceptorReturnsAPayloadReadFailure covers a header that matches but the
// payload frame is lost: the dispatcher returns the read error.
func TestInterceptorReturnsAPayloadReadFailure(t *testing.T) {
	boom := errors.New("payload lost")
	i := &interceptor{Codec: &defaultCodec{}, Options: withBuiltinCodec(), Sender: &recordSender{}, desc: &api.EchoService_ServiceDesc, imp: &testEcho{}}
	recv := &sliceRecver{
		bufs: []Buffer{&trackedBuffer{data: marshalProto(t, &api.CallOptions{
			FullMethodName: api.EchoService_Echo_FullMethodName,
			EncodingName:   encoding.Name,
		})}},
		err: boom,
	}
	if err := i.interceptor(context.Background(), recv); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}

// TestEmptyInterceptorReturnsAPayloadReadFailure covers the fallback route with
// a lost payload.
func TestEmptyInterceptorReturnsAPayloadReadFailure(t *testing.T) {
	boom := errors.New("payload lost")
	i := &interceptor{Codec: &defaultCodec{}, Options: withBuiltinCodec(), Sender: &recordSender{}, desc: &api.EchoService_ServiceDesc}
	recv := &sliceRecver{
		bufs: []Buffer{&trackedBuffer{data: marshalProto(t, &api.CallOptions{
			FullMethodName: "/api.EchoService/Nope",
			EncodingName:   encoding.Name,
		})}},
		err: boom,
	}
	if err := i.interceptor(context.Background(), recv); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}

// TestHandleServesOneCall covers the per-connection loop: two frames in, a
// header/body pair out.
func TestHandleServesOneCall(t *testing.T) {
	so := newServerOptions()
	cli, srv := net.Pipe()
	defer func() { _ = cli.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- so.Handle(ctx, srv) }()

	mustWriteFrame(t, cli, marshalProto(t, &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		StreamID:       5,
		EncodingName:   encoding.Name,
	}))
	mustWriteFrame(t, cli, marshalProto(t, &api.EchoRequest{Message: "handle"}))

	header := headerFrame(t, readFrame(t, cli))
	if header.Code != uint32(codes.OK) || header.StreamID != 5 {
		t.Errorf("reply header = %+v, want OK on stream 5", header)
	}
	var resp api.EchoResponse
	if err := decodeProtoFrame(t, readFrame(t, cli), &resp); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if resp.Message != "handle!" {
		t.Errorf("reply = %q, want handle!", resp.Message)
	}

	_ = cli.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Handle returned nil after the connection broke")
		}
	case <-time.After(time.Second):
		t.Fatal("Handle did not return after the connection broke")
	}
}

// TestHandleReportsAMalformedHeader covers a frame that is not a header: Handle
// returns InvalidArgument and closes the connection.
func TestHandleReportsAMalformedHeader(t *testing.T) {
	so := newServerOptions()
	cli, srv := net.Pipe()
	defer func() { _ = cli.Close() }()
	done := make(chan error, 1)
	go func() { done <- so.Handle(context.Background(), srv) }()

	mustWriteFrame(t, cli, []byte{0xff, 0xff, 0xff})
	select {
	case err := <-done:
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("code = %v, want InvalidArgument", status.Code(err))
		}
	case <-time.After(time.Second):
		t.Fatal("Handle did not return after a malformed header")
	}
}

// TestHandleStopsOnCancel covers shutdown: a canceled context closes the channel
// under a blocked read, so Handle returns promptly.
func TestHandleStopsOnCancel(t *testing.T) {
	so := newServerOptions()
	cli, srv := net.Pipe()
	defer func() { _ = cli.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- so.Handle(ctx, srv) }()

	cancel()
	select {
	case err := <-done:
		_ = err // Any error is fine: the point is that Handle returns.
	case <-time.After(time.Second):
		t.Fatal("Handle did not return after cancel")
	}
}
