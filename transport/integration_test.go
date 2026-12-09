package transport

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// startTestTCPServer serves explicitly registered EchoService until stop returns.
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

func TestDialServesUnaryAndUnifiedClientStream(t *testing.T) {
	addr, stop := startTestTCPServer(t)
	defer stop()
	conn, err := Dial(addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var unary api.EchoResponse
	if err := conn.Invoke(ctx, api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "unary"}, &unary); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if unary.Message != "unary!" {
		t.Errorf("unary response = %q, want unary!", unary.Message)
	}

	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{StreamName: "Upload", ClientStreams: true}, api.EchoService_Echo_FullMethodName)
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	if err := stream.SendMsg(&api.EchoRequest{Message: "stream"}); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	var streamed api.EchoResponse
	if err := stream.RecvMsg(&streamed); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if streamed.Message != "stream!" {
		t.Errorf("stream response = %q, want stream!", streamed.Message)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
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

func TestDialContextCancellationDoesNotOwnConnection(t *testing.T) {
	addr, stop := startTestTCPServer(t)
	defer stop()
	dialCtx, cancelDial := context.WithCancel(context.Background())
	conn, err := DialContext(dialCtx, addr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer func() { _ = conn.Close() }()
	cancelDial()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var out api.EchoResponse
	if err := conn.Invoke(ctx, api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "alive"}, &out); err != nil {
		t.Fatalf("Invoke after dial cancellation: %v", err)
	}
	if out.Message != "alive!" {
		t.Errorf("Message = %q, want alive!", out.Message)
	}
}

func TestConcurrentUnaryCallsStayOnTheirOwnStreams(t *testing.T) {
	addr, stop := startTestTCPServer(t)
	defer stop()
	conn, err := Dial(addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const calls = 20
	var wg sync.WaitGroup
	errs := make(chan error, calls)
	for i := range calls {
		wg.Go(func() {
			message := fmt.Sprintf("call-%d", i)
			var out api.EchoResponse
			if err := conn.Invoke(ctx, api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: message}, &out); err != nil {
				errs <- err
				return
			}
			if out.Message != message+"!" {
				errs <- fmt.Errorf("response = %q, want %q", out.Message, message+"!")
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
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
	if sender.closes.Load() != 1 || c.maxStreams != 0 {
		t.Errorf("Handle cleanup closes/maxStreams = %d/%d", sender.closes.Load(), c.maxStreams)
	}
}
