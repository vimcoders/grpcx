package balancer

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/transport"

	"google.golang.org/grpc"
)

// echoMethod is the unary handler the transport server dispatches. It ignores
// the service value and appends "!" to the request message.
func echoMethod(_ any, _ context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
	req := new(api.EchoRequest)
	if err := dec(req); err != nil {
		return nil, err
	}
	return &api.EchoResponse{Message: req.Message + "!"}, nil
}

// serveEcho starts a transport server on a free port and returns its address.
// The listener and every connection handler stop when the returned cancel runs.
func serveEcho(t *testing.T) (string, func()) {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	so := transport.DefaultServerOptions()
	desc := &grpc.ServiceDesc{
		ServiceName: api.EchoService_ServiceDesc.ServiceName,
		Methods: []grpc.MethodDesc{{
			MethodName: api.EchoService_ServiceDesc.Methods[0].MethodName,
			Handler:    echoMethod,
		}},
	}
	so.RegisterService(desc, nil)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				_ = so.Handle(ctx, conn)
			})
		}
	}()

	stop := func() {
		cancel()
		_ = l.Close()
		wg.Wait()
	}
	return l.Addr().String(), stop
}

// TestDialConnectsToAServer covers the package-level entry point: Dial and
// DialContext resolve the endpoint, keepalive starts, and the picked backend
// carries a real unary call.
func TestDialConnectsToAServer(t *testing.T) {
	addr, stop := serveEcho(t)
	defer stop()

	p, err := Dial(addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })

	if p.(*RoundRobin).Limit() <= 0 {
		t.Fatalf("limit = %d, want a live pool", p.(*RoundRobin).Limit())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rt, err := p.Pick(ctx, PickInfo{})
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}

	var resp api.EchoResponse
	if err := rt.Invoke(ctx, api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "dial"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "dial!" {
		t.Errorf("reply = %q, want dial!", resp.Message)
	}
}

// TestDialContextReportsAResolveFailure covers the error path: an endpoint with
// no host fails the build instead of producing a picker nobody can add to.
func TestDialContextReportsAResolveFailure(t *testing.T) {
	if _, err := DialContext(context.Background(), ""); err == nil {
		t.Fatal("DialContext succeeded for an endpoint with no host")
	}
}
