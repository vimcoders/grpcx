package transport

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/vimcoders/grpcx/generated/api"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// trackedBuffer is a Buffer that records whether Free was called, so a test can
// pin the ownership rule a code path promises.
type trackedBuffer struct {
	data  []byte
	freed bool
}

// Free records the call.
func (b *trackedBuffer) Free() { b.freed = true }

// ReadOnlyData returns the bytes.
func (b *trackedBuffer) ReadOnlyData() []byte { return b.data }

// sliceRecver hands out preloaded buffers in order and then reports err.
type sliceRecver struct {
	bufs []Buffer
	err  error
}

// Recv returns the next queued buffer, or the configured error once the queue
// is empty.
func (r *sliceRecver) Recv() (Buffer, error) {
	if len(r.bufs) == 0 {
		if r.err != nil {
			return nil, r.err
		}
		return nil, io.EOF
	}
	b := r.bufs[0]
	r.bufs = r.bufs[1:]
	return b, nil
}

// recordSender records every frame a send produced.
type recordSender struct {
	frames [][]byte
	err    error
	closed int
}

// Send records each slice as one frame, copying the bytes so the caller may
// still free its buffer.
func (s *recordSender) Send(p ...[]byte) error {
	if s.err != nil {
		return s.err
	}
	for _, b := range p {
		s.frames = append(s.frames, append([]byte(nil), b...))
	}
	return nil
}

// Close records the call.
func (s *recordSender) Close() error {
	s.closed++
	return nil
}

// stubTransportCodec is a transport Codec a test can steer.
type stubTransportCodec struct {
	name      string
	marshal   func(any) (Buffer, error)
	unmarshal func(Buffer, any) error
}

// Name returns the configured subtype.
func (c stubTransportCodec) Name() string { return c.name }

// Marshal runs the configured hook.
func (c stubTransportCodec) Marshal(v any) (Buffer, error) {
	if c.marshal == nil {
		return emptyBuffer(nil), nil
	}
	return c.marshal(v)
}

// Unmarshal runs the configured hook.
func (c stubTransportCodec) Unmarshal(b Buffer, v any) error {
	if c.unmarshal == nil {
		return nil
	}
	return c.unmarshal(b, v)
}

// marshalProto encodes msg with the built-in protobuf codec and fails the test
// on error.
func marshalProto(t *testing.T, msg proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(msg)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	return b
}

// mustWriteFrame writes one frame and fails the test on a write error. Use it
// only from the test goroutine: writeFrame itself is safe to call elsewhere.
func mustWriteFrame(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	if err := writeFrame(conn, payload); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

// headerFrame decodes one frame as a request or reply header. The result is a
// pointer because api.CallOptions carries protobuf state that must not be copied.
func headerFrame(t *testing.T, b []byte) *api.CallOptions {
	t.Helper()
	var opt api.CallOptions
	if err := proto.Unmarshal(b, &opt); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	return &opt
}

// decodeProtoFrame decodes a payload frame into msg.
func decodeProtoFrame(t *testing.T, b []byte, msg proto.Message) error {
	t.Helper()
	return proto.Unmarshal(b, msg)
}

// withBuiltinCodec returns default options with the built-in codec appended last,
// the way DialContext and DefaultServerOptions build their registries.
func withBuiltinCodec(opts ...Option) Options {
	opt := DefaultOptions()
	for _, o := range opts {
		o(&opt)
	}
	opt.registeredCodecs = append(opt.registeredCodecs, opt.defaultCodec())
	return opt
}

// testEcho is the service the end-to-end fixtures register. echo lets a test
// replace the handler body.
type testEcho struct {
	api.UnimplementedEchoServiceServer
	echo func(context.Context, *api.EchoRequest) (*api.EchoResponse, error)
}

// Echo implements api.EchoServiceServer.
func (s *testEcho) Echo(ctx context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
	if s.echo != nil {
		return s.echo(ctx, req)
	}
	return &api.EchoResponse{Message: req.Message + "!"}, nil
}

// echoHandler is the generated unary handler for api.EchoService/Echo.
func echoHandler() grpc.MethodHandler {
	return api.EchoService_ServiceDesc.Methods[0].Handler
}

// startTestServer listens on a loopback port, serves every accepted connection
// with so, and tears the listener down when the test ends. It returns the
// address to dial. Connection errors are expected on teardown, so the handlers
// discard them rather than logging through t.
func startTestServer(t *testing.T, so ServerOptions) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { _ = so.Handle(ctx, conn) })
		}
	})
	t.Cleanup(func() {
		cancel()
		_ = l.Close()
		wg.Wait()
	})
	return l.Addr().String()
}

// newServerOptions builds server options that register the echo service plus the
// caller's options.
func newServerOptions(opts ...ServerOption) ServerOptions {
	all := append([]ServerOption{RegisterService(&api.EchoService_ServiceDesc, &testEcho{})}, opts...)
	return DefaultServerOptions(all...)
}

// dialTestClient dials the test server and closes the transport when the test
// ends.
func dialTestClient(t *testing.T, addr string, opts ...Option) RoundTripper {
	t.Helper()
	rt, err := DialContext(context.Background(), addr, opts...)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

// newInProcClient builds a client over an in-memory pipe and starts both the
// server and the client receive loop, so a test can drive the transport without
// binding a port. The loops outlive the test body, so they must not log through
// t: closing the pipe and cancelling ctx end them with an expected error.
func newInProcClient(t *testing.T, so ServerOptions, opts ...Option) *client {
	t.Helper()
	cli, srv := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = so.Handle(ctx, srv) }()
	ch := newChannel(cli, opts...)
	rt := &client{
		SendCloser: ch,
		Options:    withBuiltinCodec(opts...),
		streams:    make(map[uint32]AwakeCloser),
		unaryID:    1,
		streamID:   2,
	}
	go func() { _ = rt.Handle(context.WithoutCancel(context.Background()), ch) }()
	t.Cleanup(func() {
		_ = rt.Close()
		cancel()
		_ = cli.Close()
		_ = srv.Close()
	})
	return rt
}
