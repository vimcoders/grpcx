package grpcx

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/transport"

	"google.golang.org/grpc"
)

// echoImpl is the service the end-to-end test registers.
type echoImpl struct {
	api.UnimplementedEchoServiceServer
}

// Echo implements api.EchoServiceServer.
func (e *echoImpl) Echo(_ context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
	return &api.EchoResponse{Message: req.Message + "!"}, nil
}

var _ grpc.ServiceRegistrar = (*Server)(nil)

// TestNewServerWiresHandlerAndRegistrar covers construction: the two halves of
// Server point at the same ServerOptions, so a registration reaches the handler
// that serves connections.
func TestNewServerWiresHandlerAndRegistrar(t *testing.T) {
	s := NewServer()
	handler, ok := s.Handler.(*transport.ServerOptions)
	if !ok {
		t.Fatalf("Handler is %T, want *transport.ServerOptions", s.Handler)
	}
	registrar, ok := s.ServiceRegistrar.(*transport.ServerOptions)
	if !ok {
		t.Fatalf("ServiceRegistrar is %T, want *transport.ServerOptions", s.ServiceRegistrar)
	}
	if handler != registrar {
		t.Error("Handler and ServiceRegistrar are different values")
	}
}

// TestNewServerRegistersTheService covers the promoted RegisterService and the
// codec registry the options carry: the descriptor lands on the options the
// handler serves from, and the built-in content-subtype resolves to a codec that
// can marshal a message.
func TestNewServerRegistersTheService(t *testing.T) {
	s := NewServer()
	s.RegisterService(&api.EchoService_ServiceDesc, &echoImpl{})
	so := s.Handler.(*transport.ServerOptions)
	codec, err := so.GetCodec(encoding.Name)
	if err != nil {
		t.Fatalf("GetCodec(%q): %v", encoding.Name, err)
	}
	buf, err := codec.Marshal(&api.EchoResponse{Message: "hi"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	buf.Free()
}

// freeAddr returns a loopback address that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("release the port: %v", err)
	}
	return addr
}

// TestListenAndServeStopsOnCancel covers the shutdown path: a canceled context
// closes the listener, and Accept's closed error is folded into nil.
func TestListenAndServeStopsOnCancel(t *testing.T) {
	s := NewServer()
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() { errs <- s.ListenAndServe(ctx, addr) }()

	waitForPort(t, addr)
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

// TestListenAndServeServesEcho covers the whole stack: a real listener, the
// balancer dialing it, and one unary call through the transport.
func TestListenAndServeServesEcho(t *testing.T) {
	s := NewServer()
	s.RegisterService(&api.EchoService_ServiceDesc, &echoImpl{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr := freeAddr(t)
	errs := make(chan error, 1)
	go func() { errs <- s.ListenAndServe(ctx, addr) }()

	waitForPort(t, addr)
	cli, err := DialContext(ctx, addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	var resp api.EchoResponse
	callCtx, callCancel := context.WithTimeout(ctx, 2*time.Second)
	defer callCancel()
	if err := cli.Invoke(callCtx, api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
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

// waitForPort blocks until addr accepts a TCP connection, which is the only
// signal that ListenAndServe has installed its listener: the listen happens
// inside the server goroutine, so an early dial reaches a closed port, and the
// balancer swallows that dial failure and keeps an empty pool instead of
// failing the build.
func waitForPort(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("port %s never accepted a connection", addr)
}

// TestListenAndServeReportsABusyAddress covers the listen error: it comes back
// as itself instead of being folded into nil.
func TestListenAndServeReportsABusyAddress(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })

	s := NewServer()
	if err := s.ListenAndServe(context.Background(), l.Addr().String()); err == nil {
		t.Fatal("ListenAndServe on a busy address returned nil")
	}
}

// stubServerCodec is a codec the server registry can hold without changing the
// wire format: nothing in this test calls it.
type stubServerCodec struct{}

// Name implements encoding.Codec.
func (stubServerCodec) Name() string { return "stub" }

// Marshal implements encoding.Codec.
func (stubServerCodec) Marshal(any) ([]byte, error) { return []byte{}, nil }

// Unmarshal implements encoding.Codec.
func (stubServerCodec) Unmarshal([]byte, any) error { return nil }

// TestServerOptionsApply covers the four wrappers: a codec reaches the registry
// under its own name, and the interceptor, read timeout and write timeout are
// accepted by a server that then serves a call through the interceptor.
func TestServerOptionsApply(t *testing.T) {
	var intercepted atomic.Int32
	s := NewServer(
		UnaryServerInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			intercepted.Add(1)
			return handler(ctx, req)
		}),
		WithServerCodec(stubServerCodec{}),
		WithServerReadTimeout(5*time.Second),
		WithServerWriteTimeout(5*time.Second),
	)
	s.RegisterService(&api.EchoService_ServiceDesc, &echoImpl{})

	if _, err := s.Handler.(*transport.ServerOptions).GetCodec("stub"); err != nil {
		t.Fatalf("GetCodec(stub): %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr := freeAddr(t)
	errs := make(chan error, 1)
	go func() { errs <- s.ListenAndServe(ctx, addr) }()
	waitForPort(t, addr)

	cli, err := DialContext(ctx, addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer func() { _ = cli.Close() }()

	var resp api.EchoResponse
	if err := cli.Invoke(ctx, api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "opt"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "opt!" {
		t.Errorf("reply = %q, want opt!", resp.Message)
	}
	if got := intercepted.Load(); got != 1 {
		t.Errorf("interceptor ran %d times, want 1", got)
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
