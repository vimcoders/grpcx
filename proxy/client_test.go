package proxy

import (
	"context"
	"testing"

	"github.com/vimcoders/grpcx"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// The router must satisfy the interface its routes are built from without
// relying on its nil embedded connection.
var _ grpcx.ClientConnInterface = (*Client)(nil)

// fakeConn records what the router hands it and returns whatever the test
// configured.
type fakeConn struct {
	invoked []string
	rtCalls int
	closes  int
	err     error
}

// Invoke implements grpc.ClientConnInterface.
func (f *fakeConn) Invoke(_ context.Context, method string, _, _ any, _ ...grpc.CallOption) error {
	f.invoked = append(f.invoked, method)
	return f.err
}

// NewStream implements grpc.ClientConnInterface.
func (f *fakeConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Unimplemented.Err()
}

// RoundTrip implements grpcx.ClientConnInterface.
func (f *fakeConn) RoundTrip(_ context.Context, _ []byte, _ ...grpcx.CallOption) (grpcx.Buffer, error) {
	f.rtCalls++
	return nil, f.err
}

// Close implements grpcx.ClientConnInterface.
func (f *fakeConn) Close() error {
	f.closes++
	return nil
}

// service is one route's descriptor.
func service(name string, methods ...string) grpc.ServiceDesc {
	sd := grpc.ServiceDesc{ServiceName: name}
	for _, m := range methods {
		sd.Methods = append(sd.Methods, grpc.MethodDesc{MethodName: m})
	}
	return sd
}

// twoRoutes routes /api.EchoService/Echo to a and /api.PingService/Ping to b.
func twoRoutes() (*Client, *fakeConn, *fakeConn) {
	a, b := &fakeConn{}, &fakeConn{}
	c := &Client{desc: []ServiceDesc{
		{ServiceDesc: service("api.EchoService", "Echo"), ClientConnInterface: a},
		{ServiceDesc: service("api.PingService", "Ping"), ClientConnInterface: b},
	}}
	return c, a, b
}

// TestRoundTripRoutesByMethodName covers the framed path: the route owning the
// service and method named on the wire is the one that sends it.
func TestRoundTripRoutesByMethodName(t *testing.T) {
	c, a, b := twoRoutes()
	opt := &grpcx.CallOptions{FullMethodName: "/api.PingService/Ping"}
	if _, err := c.RoundTrip(context.Background(), []byte("x"), opt); err != nil {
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
	c := &Client{desc: []ServiceDesc{
		{ServiceDesc: service("api.EchoService", "Other"), ClientConnInterface: a},
	}}
	opt := &grpcx.CallOptions{FullMethodName: "/api.EchoService/Echo"}
	_, err := c.RoundTrip(context.Background(), []byte("x"), opt)
	if got := status.Code(err); got != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", got)
	}
	if a.rtCalls != 0 {
		t.Errorf("unmatched route saw %d round trips, want 0", a.rtCalls)
	}
}

// TestRoundTripWithNoOptionsIsUnimplemented covers a call that names no method:
// nothing matches, so the router reports Unimplemented.
func TestRoundTripWithNoOptionsIsUnimplemented(t *testing.T) {
	c, _, _ := twoRoutes()
	if _, err := c.RoundTrip(context.Background(), nil); status.Code(err) != codes.Unimplemented {
		t.Errorf("err = %v, want Unimplemented", err)
	}
}

// TestRoundTripPropagatesTheRouteError covers a failing route: its error is the
// router's error.
func TestRoundTripPropagatesTheRouteError(t *testing.T) {
	boom := status.Unavailable.Err()
	a := &fakeConn{err: boom}
	c := &Client{desc: []ServiceDesc{{ServiceDesc: service("api.EchoService", "Echo"), ClientConnInterface: a}}}
	opt := &grpcx.CallOptions{FullMethodName: "/api.EchoService/Echo"}
	if _, err := c.RoundTrip(context.Background(), nil, opt); status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable", status.Code(err))
	}
}

// TestRoundTripFallsBackToABareMethodName covers the alias form: a call that
// names only the method still reaches the route that declares it.
func TestRoundTripFallsBackToABareMethodName(t *testing.T) {
	c, a, b := twoRoutes()
	opt := &grpcx.CallOptions{FullMethodName: "Ping"}
	if _, err := c.RoundTrip(context.Background(), []byte("x"), opt); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if b.rtCalls != 1 || a.rtCalls != 0 {
		t.Errorf("round trips a=%d b=%d, want a=0 b=1", a.rtCalls, b.rtCalls)
	}
}

// TestRoundTripBareNameResolvesByRegistrationOrder covers the ambiguity: two
// services declare the same method, so the bare name reaches the first route
// registered and the later one is never consulted.
func TestRoundTripBareNameResolvesByRegistrationOrder(t *testing.T) {
	first, second := &fakeConn{}, &fakeConn{}
	c := &Client{desc: []ServiceDesc{
		{ServiceDesc: service("api.EchoService", "Echo"), ClientConnInterface: first},
		{ServiceDesc: service("api.PingService", "Echo"), ClientConnInterface: second},
	}}
	opt := &grpcx.CallOptions{FullMethodName: "Echo"}
	if _, err := c.RoundTrip(context.Background(), nil, opt); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if first.rtCalls != 1 || second.rtCalls != 0 {
		t.Errorf("round trips first=%d second=%d, want first=1 second=0", first.rtCalls, second.rtCalls)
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
	c := &Client{desc: []ServiceDesc{{ServiceDesc: service("api.EchoService", "Echo"), ClientConnInterface: a}}}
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

// TestZeroValueRouterIsUsable covers the documented zero value: an empty Client
// answers every call with Unimplemented and closes without an error.
func TestZeroValueRouterIsUsable(t *testing.T) {
	var c Client
	if err := c.Invoke(context.Background(), "/x/Y", nil, nil); status.Code(err) != codes.Unimplemented {
		t.Errorf("Invoke err = %v, want Unimplemented", err)
	}
	if _, err := c.RoundTrip(context.Background(), nil); status.Code(err) != codes.Unimplemented {
		t.Errorf("RoundTrip err = %v, want Unimplemented", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// TestNewStreamRejectsEveryStream covers the explicit interface method on both a
// zero-value router and one with routes: neither may fall through to the nil
// embedded connection, and a routed stream is still outside grpcx's unary model.
func TestNewStreamRejectsEveryStream(t *testing.T) {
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
