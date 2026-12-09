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

func echoMethod(_ any, _ context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
	req := new(api.EchoRequest)
	if err := dec(req); err != nil {
		return nil, err
	}
	return &api.EchoResponse{Message: req.Message + "!"}, nil
}

// serveEcho starts a transport server without registering HealthService. The
// balancer must still accept its Unimplemented health response as a live peer.
func serveEcho(t *testing.T) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	so := transport.DefaultServerOptions()
	so.RegisterService(&grpc.ServiceDesc{
		ServiceName: api.EchoService_ServiceDesc.ServiceName,
		Methods: []grpc.MethodDesc{{
			MethodName: api.EchoService_ServiceDesc.Methods[0].MethodName,
			Handler:    echoMethod,
		}},
	}, nil)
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

func TestDialConnectsToHealthUnawareServer(t *testing.T) {
	addr, stop := serveEcho(t)
	defer stop()
	p, err := Dial(addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if got := len(p.(*RoundRobin).cc); got != 1 {
		t.Fatalf("pool size = %d, want 1", got)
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

func TestDialContextReportsResolveFailure(t *testing.T) {
	if _, err := DialContext(context.Background(), ""); err == nil {
		t.Fatal("DialContext succeeded for an endpoint with no host")
	}
}
