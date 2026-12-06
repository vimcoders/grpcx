package transport

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// startTestTCPServer serves EchoService and the built-in health service until
// the returned stop function closes the listener and waits for all handlers.
func startTestTCPServer(t *testing.T, opts ...ServerOption) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	so := DefaultServerOptions(opts...)
	so.RegisterService(&api.EchoService_ServiceDesc, &testEchoServer{})
	ctx, cancel := context.WithCancel(context.Background())
	var handlers sync.WaitGroup
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			handlers.Go(func() { _ = so.Handle(ctx, conn) })
		}
	}()
	stop := func() {
		cancel()
		_ = listener.Close()
		<-acceptDone
		handlers.Wait()
	}
	return listener.Addr().String(), stop
}

func TestDialContextServesHealthUnaryAndClientStream(t *testing.T) {
	var intercepted atomic.Int32
	addr, stop := startTestTCPServer(t,
		UnaryServerInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			intercepted.Add(1)
			return handler(ctx, req)
		}),
		WithServerTimeout(200*time.Millisecond),
		WithServerReadTimeout(2*time.Second),
		WithServerWriteTimeout(2*time.Second),
	)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := DialContext(ctx, addr, WithTimeout(200*time.Millisecond), WithReadTimeout(2*time.Second), WithWriteTimeout(2*time.Second))
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()
	if err := conn.(interface{ Ping(context.Context) error }).Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	response := &api.EchoResponse{}
	if err := conn.Invoke(ctx, api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "network"}, response); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if response.Message != "network!" {
		t.Errorf("response = %q, want network!", response.Message)
	}
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{StreamName: "Echo", ClientStreams: true}, api.EchoService_Echo_FullMethodName)
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	if err := stream.SendMsg(&api.EchoRequest{Message: "stream"}); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	response.Reset()
	if err := stream.RecvMsg(response); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if response.Message != "stream!" {
		t.Errorf("stream response = %q, want stream!", response.Message)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	if got := intercepted.Load(); got != 3 {
		t.Errorf("interceptor calls = %d, want health, unary and stream", got)
	}
}

func TestDialReportsRemoteStatusAndClosedTransport(t *testing.T) {
	addr, stop := startTestTCPServer(t)
	defer stop()
	conn, err := Dial(addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = conn.Invoke(ctx, "/api.EchoService/Missing", &api.EchoRequest{}, &api.EchoResponse{})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("unknown method code = %v, want Unimplemented", status.Code(err))
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	err = conn.Invoke(ctx, api.EchoService_Echo_FullMethodName, &api.EchoRequest{}, &api.EchoResponse{})
	if status.Code(err) != codes.Unavailable {
		t.Errorf("Invoke after Close code = %v, want Unavailable", status.Code(err))
	}
}

func TestServerHandleHonorsCanceledContext(t *testing.T) {
	server, client := net.Pipe()
	defer func() { _ = client.Close() }()
	so := DefaultServerOptions()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := so.Handle(ctx, server); status.Code(err) != codes.Canceled {
		t.Errorf("Handle error = %v, want Canceled", err)
	}
}

func TestClientHandleHonorsCanceledContext(t *testing.T) {
	c, sender := newTestClient()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Handle(ctx, &sliceRecver{}); status.Code(err) != codes.Canceled {
		t.Errorf("Handle error = %v, want Canceled", err)
	}
	if sender.closes != 1 || c.maxStreams != 0 {
		t.Errorf("Handle cleanup closes/maxStreams = %d/%d", sender.closes, c.maxStreams)
	}
}
