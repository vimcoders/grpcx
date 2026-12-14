package otel

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/vimcoders/grpcx"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// The router must satisfy the interface its routes are built from without
// relying on its nil embedded connection.
var _ grpcx.RoundTripper = (*Client)(nil)

// fakeConn records what the router hands it and returns whatever the test
// configured.
type fakeConn struct {
	invoked          []string
	streams          []string
	roundTripMethods []string
	invokeCtx        context.Context
	streamCtx        context.Context
	roundTripCtx     context.Context
	rtCalls          int
	closes           int
	err              error
	closeErr         error
}

// Invoke implements grpc.ClientConnInterface.
func (f *fakeConn) Invoke(ctx context.Context, method string, _, _ any, _ ...grpc.CallOption) error {
	f.invokeCtx = ctx
	f.invoked = append(f.invoked, method)
	return f.err
}

// NewStream records the method and rejects the stream: with a configured error
// it reports that error, otherwise Unimplemented, since the fake has no stream.
func (f *fakeConn) NewStream(ctx context.Context, _ *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	f.streamCtx = ctx
	f.streams = append(f.streams, method)
	if f.err == nil {
		return nil, status.Unimplemented.Err()
	}
	return nil, f.err
}

// RoundTrip implements grpcx.ClientConnInterface.
func (f *fakeConn) RoundTrip(ctx context.Context, method string, _ []byte, _ ...grpcx.CallOption) (grpcx.Buffer, error) {
	f.roundTripCtx = ctx
	f.rtCalls++
	f.roundTripMethods = append(f.roundTripMethods, method)
	return nil, f.err
}

// Close implements grpcx.ClientConnInterface and returns the configured error
// so tests can verify that the router deliberately discards backend close errors.
func (f *fakeConn) Close() error {
	f.closes++
	return f.closeErr
}

// service is one route's descriptor.
func service(name string, methods ...string) *grpc.ServiceDesc {
	sd := &grpc.ServiceDesc{ServiceName: name}
	for _, m := range methods {
		sd.Methods = append(sd.Methods, grpc.MethodDesc{MethodName: m})
	}
	return sd
}

// route converts a gRPC descriptor to the router's current private route form.
func route(sd *grpc.ServiceDesc, conn grpcx.RoundTripper) desc {
	d := desc{name: sd.ServiceName, cc: conn}
	for _, method := range sd.Methods {
		d.methods = append(d.methods, method.MethodName)
	}
	return d
}

// twoRoutes routes /api.EchoService/Echo to a and /api.PingService/Ping to b.
func twoRoutes() (*Client, *fakeConn, *fakeConn) {
	a, b := &fakeConn{}, &fakeConn{}
	c := &Client{desc: []desc{
		route(service("api.EchoService", "Echo"), a),
		route(service("api.PingService", "Ping"), b),
	}}
	return c, a, b
}

// TestRoundTripRoutesByMethodName covers the framed path: the route owning the
// explicit service and method is the one that sends it.
func TestRoundTripRoutesByMethodName(t *testing.T) {
	c, a, b := twoRoutes()
	if _, err := c.RoundTrip(context.Background(), "/api.PingService/Ping", []byte("x")); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if b.rtCalls != 1 || a.rtCalls != 0 {
		t.Errorf("round trips a=%d b=%d, want a=0 b=1", a.rtCalls, b.rtCalls)
	}
}

// TestRoundTripSkipsRoutesWithoutTheMethod covers the descriptor match: a
// service that carries the right name but not the method is not selected.
func TestRoundTripSkipsRoutesWithoutTheMethod(t *testing.T) {
	a := &fakeConn{}
	c := &Client{desc: []desc{
		route(service("api.EchoService", "Other"), a),
	}}
	_, err := c.RoundTrip(context.Background(), "/api.EchoService/Echo", []byte("x"))
	if got := status.Code(err); got != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", got)
	}
	if a.rtCalls != 0 {
		t.Errorf("unmatched route saw %d round trips, want 0", a.rtCalls)
	}
}

// TestRoundTripWithNoMethodIsUnimplemented covers a call that names no method:
// nothing matches, so the router reports Unimplemented.
func TestRoundTripWithNoMethodIsUnimplemented(t *testing.T) {
	c, _, _ := twoRoutes()
	if _, err := c.RoundTrip(context.Background(), "", nil); status.Code(err) != codes.Unimplemented {
		t.Errorf("err = %v, want Unimplemented", err)
	}
}

// TestRoundTripPropagatesTheRouteError covers a failing route: its error is the
// router's error.
func TestRoundTripPropagatesTheRouteError(t *testing.T) {
	boom := status.Unavailable.Err()
	a := &fakeConn{err: boom}
	c := &Client{desc: []desc{route(service("api.EchoService", "Echo"), a)}}
	if _, err := c.RoundTrip(context.Background(), "/api.EchoService/Echo", nil); status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable", status.Code(err))
	}
}

// TestRoundTripFallsBackToABareMethodName covers the alias form: a call that
// names only the method still reaches the route that declares it.
func TestRoundTripFallsBackToABareMethodName(t *testing.T) {
	c, a, b := twoRoutes()
	if _, err := c.RoundTrip(context.Background(), "Ping", []byte("x")); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if b.rtCalls != 1 || a.rtCalls != 0 {
		t.Errorf("round trips a=%d b=%d, want a=0 b=1", a.rtCalls, b.rtCalls)
	}
	if got := b.roundTripMethods[0]; got != "/api.PingService/Ping" {
		t.Errorf("forwarded method = %q, want canonical PingService path", got)
	}
}

// TestRoundTripBareNameResolvesByRegistrationOrder covers the ambiguity: two
// services declare the same method, so the bare name reaches the first route
// registered and the later one is never consulted.
func TestRoundTripBareNameResolvesByRegistrationOrder(t *testing.T) {
	first, second := &fakeConn{}, &fakeConn{}
	c := &Client{desc: []desc{
		route(service("api.EchoService", "Echo"), first),
		route(service("api.PingService", "Echo"), second),
	}}
	if _, err := c.RoundTrip(context.Background(), "Echo", nil); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if first.rtCalls != 1 || second.rtCalls != 0 {
		t.Errorf("round trips first=%d second=%d, want first=1 second=0", first.rtCalls, second.rtCalls)
	}
}

// TestRoundTripUnknownServiceFallsBackToMethod covers the second matching pass:
// it uses the final path segment even when the caller supplied a service, then
// rewrites the forwarded method to the selected route's canonical path.
func TestRoundTripUnknownServiceFallsBackToMethod(t *testing.T) {
	c, a, b := twoRoutes()
	if _, err := c.RoundTrip(context.Background(), "/api.UnknownService/Ping", nil); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if a.rtCalls != 0 || b.rtCalls != 1 || b.roundTripMethods[0] != "/api.PingService/Ping" {
		t.Errorf("routes/method = %d/%d/%q", a.rtCalls, b.rtCalls, b.roundTripMethods[0])
	}
}

// TestInvokeRoutesByMethodName covers the unary path: the route owning the
// method receives it under the caller's method name.
func TestInvokeRoutesByMethodName(t *testing.T) {
	c, a, b := twoRoutes()
	if err := c.Invoke(context.Background(), "/api.EchoService/Echo", nil, nil); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if len(a.invoked) != 1 || a.invoked[0] != "/api.EchoService/Echo" {
		t.Errorf("a invoked %v, want the method once", a.invoked)
	}
	if len(b.invoked) != 0 {
		t.Errorf("b invoked %v, want nothing", b.invoked)
	}
}

// TestInvokePropagatesTheRouteError covers a failing route on the unary path.
func TestInvokePropagatesTheRouteError(t *testing.T) {
	boom := status.Unavailable.Err()
	a := &fakeConn{err: boom}
	c := &Client{desc: []desc{route(service("api.EchoService", "Echo"), a)}}
	if err := c.Invoke(context.Background(), "/api.EchoService/Echo", nil, nil); status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable", status.Code(err))
	}
}

// TestInvokeReportsUnimplementedForAnUnknownMethod covers a method no route
// declares: the unary path reports it the same way the framed path does.
func TestInvokeReportsUnimplementedForAnUnknownMethod(t *testing.T) {
	c, a, _ := twoRoutes()
	err := c.Invoke(context.Background(), "/x/Y", nil, nil)
	if got := status.Code(err); got != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", got)
	}
	if len(a.invoked) != 0 {
		t.Errorf("unknown method reached a route: %v", a.invoked)
	}
}

// TestInvokeSkipsRoutesWithoutTheMethod verifies that a matching service name
// is not enough: lookup continues without forwarding to that route.
func TestInvokeSkipsRoutesWithoutTheMethod(t *testing.T) {
	conn := &fakeConn{}
	c := &Client{desc: []desc{route(service("api.EchoService", "Other"), conn)}}
	if err := c.Invoke(context.Background(), "/api.EchoService/Echo", nil, nil); status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
	if len(conn.invoked) != 0 {
		t.Errorf("route without Echo received calls: %v", conn.invoked)
	}
}

// TestInvokeRequiresTheCanonicalForm covers the asymmetry with RoundTrip: the
// bare name that the framed path accepts never matches on the unary path.
func TestInvokeRequiresTheCanonicalForm(t *testing.T) {
	c, a, _ := twoRoutes()
	if err := c.Invoke(context.Background(), "Echo", nil, nil); status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
	if len(a.invoked) != 0 {
		t.Errorf("bare name reached a route: %v", a.invoked)
	}
}

// TestCloseClosesEveryRoute covers teardown: each routed connection is closed,
// and the router reports no error.
func TestCloseClosesEveryRoute(t *testing.T) {
	c, a, b := twoRoutes()
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if a.closes != 1 || b.closes != 1 {
		t.Errorf("closes a=%d b=%d, want 1 each", a.closes, b.closes)
	}
}

func TestCloseDiscardsRouteErrorsAndClosesEveryRoute(t *testing.T) {
	a := &fakeConn{closeErr: status.Unavailable.Err()}
	b := &fakeConn{}
	c := &Client{desc: []desc{
		route(service("api.EchoService", "Echo"), a),
		route(service("api.PingService", "Ping"), b),
	}}
	if err := c.Close(); err != nil {
		t.Fatalf("Close returned a backend error: %v", err)
	}
	if a.closes != 1 || b.closes != 1 {
		t.Errorf("closes a=%d b=%d, want 1 each", a.closes, b.closes)
	}
}

// TestZeroValueRouterIsUsable covers the documented zero value: an empty Client
// answers every call with Unimplemented and closes without an error.
func TestZeroValueRouterIsUsable(t *testing.T) {
	var c Client
	if err := c.Invoke(context.Background(), "/x/Y", nil, nil); status.Code(err) != codes.Unimplemented {
		t.Errorf("Invoke err = %v, want Unimplemented", err)
	}
	if _, err := c.RoundTrip(context.Background(), "", nil); status.Code(err) != codes.Unimplemented {
		t.Errorf("RoundTrip err = %v, want Unimplemented", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// TestNewStreamRejectsUnknownMethods covers the lookup miss on both a
// zero-value router and one with routes: the method is not declared by any
// route, so nothing is contacted and Unimplemented comes back.
func TestNewStreamRejectsUnknownMethods(t *testing.T) {
	routed, _, _ := twoRoutes()
	for _, c := range []*Client{{}, routed} {
		stream, err := c.NewStream(context.Background(), &grpc.StreamDesc{StreamName: "Watch"}, "/api.EchoService/Watch")
		if stream != nil {
			t.Error("NewStream returned a stream")
		}
		if got := status.Code(err); got != codes.Unimplemented {
			t.Errorf("NewStream code = %v, want Unimplemented (err = %v)", got, err)
		}
	}
}

// TestNewStreamForwardsToTheOwningRoute covers the lookup hit: the route that
// declares the method receives the stream under the canonical name, and its
// error is the router's error.
func TestNewStreamForwardsToTheOwningRoute(t *testing.T) {
	boom := status.Unavailable.Err()
	a := &fakeConn{err: boom}
	c := &Client{desc: []desc{
		route(service("api.EchoService", "Watch"), a),
	}}
	stream, err := c.NewStream(context.Background(), &grpc.StreamDesc{StreamName: "Watch"}, "/api.EchoService/Watch")
	if stream != nil {
		t.Error("NewStream returned a stream from a rejecting route")
	}
	if got := status.Code(err); got != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable (err = %v)", got, err)
	}
	if len(a.streams) != 1 || a.streams[0] != "/api.EchoService/Watch" {
		t.Errorf("route saw streams %v, want the method once", a.streams)
	}
}

// TestNewStreamRequiresTheCanonicalForm covers the asymmetry with RoundTrip:
// the bare method name the framed path accepts never matches a stream.
func TestNewStreamRequiresTheCanonicalForm(t *testing.T) {
	a := &fakeConn{}
	c := &Client{desc: []desc{
		route(service("api.EchoService", "Watch"), a),
	}}
	if _, err := c.NewStream(context.Background(), &grpc.StreamDesc{StreamName: "Watch"}, "Watch"); status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
	if len(a.streams) != 0 {
		t.Errorf("bare name reached a route: %v", a.streams)
	}
}

// TestRegisterServiceReportsAnUnresolvableEndpoint covers a failed resolve: the
// error reaches the caller and no route is recorded. A .invalid name never
// resolves, so this needs no listener.
func TestRegisterServiceReportsAnUnresolvableEndpoint(t *testing.T) {
	var c Client
	err := c.RegisterService("grpcx-does-not-exist.invalid:1", service("api.EchoService", "Echo"))
	if err == nil {
		t.Fatal("RegisterService returned nil for an unresolvable endpoint")
	}
	if len(c.desc) != 0 {
		t.Errorf("routes = %d, want none after a failed resolve", len(c.desc))
	}
}

// TestRegisterServiceToleratesInitialDialFailure covers the balancer contract:
// resolution succeeded, so the route is registered with an empty pool and
// keepalive can dial the endpoint later.
func TestRegisterServiceToleratesInitialDialFailure(t *testing.T) {
	var c Client
	if err := c.RegisterService(freeAddr(t), service("api.EchoService", "Echo")); err != nil {
		t.Fatalf("RegisterService: %v", err)
	}
	defer func() { _ = c.Close() }()
	if len(c.desc) != 1 {
		t.Errorf("routes = %d, want 1 after a dial-only failure", len(c.desc))
	}
}

// proxyEcho is the service the integration test serves.
type proxyEcho struct {
	api.UnimplementedEchoServiceServer
}

// Echo implements api.EchoServiceServer.
func (proxyEcho) Echo(_ context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
	return &api.EchoResponse{Message: req.Message + "!"}, nil
}

// freeAddr returns an address nothing listens on, for the server to bind.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// waitForPort blocks until addr accepts a TCP connection.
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

// TestRegisterServiceAddsAWorkingRoute covers the success path against a real
// listener: the route is recorded, and a call through the router reaches the
// service on the other end.
func TestRegisterServiceAddsAWorkingRoute(t *testing.T) {
	s := grpcx.NewServer()
	s.RegisterService(&api.EchoService_ServiceDesc, proxyEcho{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr := freeAddr(t)
	errs := make(chan error, 1)
	go func() { errs <- s.ListenAndServe(ctx, addr) }()
	waitForPort(t, addr)

	var c Client
	if err := c.RegisterService(addr, &api.EchoService_ServiceDesc); err != nil {
		t.Fatalf("RegisterService: %v", err)
	}
	defer func() { _ = c.Close() }()
	if len(c.desc) != 1 {
		t.Fatalf("routes = %d, want 1", len(c.desc))
	}

	var resp api.EchoResponse
	if err := c.Invoke(ctx, api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "proxy"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "proxy!" {
		t.Errorf("reply = %q, want proxy!", resp.Message)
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
