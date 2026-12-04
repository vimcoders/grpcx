// Package proxy routes calls by service and method to the connection each
// service was registered over: RegisterService adds one route per descriptor,
// and every method that descriptor declares is forwarded to that route's
// connection.
package proxy

import (
	"context"
	"path"
	"slices"

	"github.com/vimcoders/grpcx"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
)

// Option is grpcx.Option, re-exported so a route can be dialed without
// importing the root package.
type Option = grpcx.Option

// CallOption is grpcx.CallOption, re-exported for the framed path.
type CallOption = grpcx.CallOption

// Buffer is grpcx.Buffer, one frame payload and the right to free it.
type Buffer = grpcx.Buffer

// ServiceDesc is one route: a service descriptor together with the connection
// its methods are forwarded to. It embeds grpc.ServiceDesc, so the route
// carries both the service name and the method list; the embedded connection is
// what a matched call reaches.
type ServiceDesc struct {
	ServiceName string
	// The pointer to the service interface. Used to check whether the user
	// provided implementation satisfies the interface requirements.
	Methods []grpc.MethodDesc
	grpcx.ClientConnInterface
}

// Client is the router: it holds every route and matches a call against them in
// registration order. Invoke, NewStream, RoundTrip and Close are defined here,
// so they never reach the embedded grpcx.ClientConnInterface, which is left nil.
// The zero value is usable: RegisterService adds routes to it, and calls made
// before registration return Unimplemented rather than reaching that nil field.
type Client struct {
	desc []ServiceDesc
	grpcx.ClientConnInterface
}

// RegisterService dials endpoint and records sd as the route served over that
// connection. The pool is built now: a resolve failure is reported here, while
// a dial that fails is retried by the balancer's keepalive pass, so an endpoint
// that is only unreachable at dial time does not fail this call. opts configure
// the connection the way grpcx.Dial takes them. Routes are matched in
// registration order, and a failed resolve leaves the routes added earlier
// alone — their connections stay open.
func (c *Client) RegisterService(endpoint string, sd *grpc.ServiceDesc, opts ...Option) error {
	cc, err := grpcx.Dial(endpoint, opts...)
	if err != nil {
		return err
	}
	desc := ServiceDesc{
		ServiceName:         sd.ServiceName,
		ClientConnInterface: cc,
	}
	desc.Methods = append(desc.Methods, sd.Methods...)
	c.desc = append(c.desc, desc)
	return nil
}

// RoundTrip forwards a framed call to the route whose descriptor declares the
// method named in the call options. The options are merged before matching, so
// a FullMethodName set by any CallOption counts. Matching tries the canonical
// "/service/method" form first and then falls back to a bare method name: when
// the call names only the method, the first route that declares it wins, so two
// services sharing a method name resolve by registration order. A call that names
// no method, and one no route declares, are both reported as Unimplemented.
func (c *Client) RoundTrip(ctx context.Context, b []byte, opts ...CallOption) (Buffer, error) {
	var opt api.CallOptions
	grpcx.MergeCallOptions(&opt, opts...)
	for _, v := range c.desc {
		if ok := slices.ContainsFunc(v.Methods, func(e grpc.MethodDesc) bool {
			return path.Join("/", v.ServiceName, e.MethodName) == opt.FullMethodName
		}); !ok {
			continue
		}
		return v.RoundTrip(ctx, b, opts...)
	}
	for _, v := range c.desc {
		if ok := slices.ContainsFunc(v.Methods, func(e grpc.MethodDesc) bool {
			return e.MethodName == opt.FullMethodName
		}); !ok {
			continue
		}
		return v.RoundTrip(ctx, b, opts...)
	}
	return nil, status.Unimplemented.Err()
}

// Invoke forwards a unary call to the route whose descriptor declares
// fullMethodName, which must be the canonical "/service/method" form: unlike
// RoundTrip there is no bare-method fallback, so a name without a service prefix
// never matches. A method no route declares is reported as Unimplemented, the
// same way RoundTrip reports a framed miss.
func (c *Client) Invoke(ctx context.Context, method string, req any, reply any, opts ...grpc.CallOption) error {
	for _, v := range c.desc {
		if ok := slices.ContainsFunc(v.Methods, func(e grpc.MethodDesc) bool {
			return path.Join("/", v.ServiceName, e.MethodName) == method
		}); !ok {
			continue
		}
		return v.Invoke(ctx, method, req, reply, opts...)
	}
	return status.Unimplemented.Err()
}

// NewStream forwards a stream request to the route whose descriptor declares
// method, matched in the canonical "/service/method" form. It is not a blanket
// rejection: the selected connection decides which descriptor shapes it
// supports (the transport rejects server streams), and a method no route
// declares is reported as Unimplemented.
func (c *Client) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	for _, v := range c.desc {
		if ok := slices.ContainsFunc(v.Methods, func(e grpc.MethodDesc) bool {
			return path.Join("/", v.ServiceName, e.MethodName) == method
		}); !ok {
			continue
		}
		return v.NewStream(ctx, desc, method, opts...)
	}
	return nil, status.Unimplemented.Err()
}

// Close closes every routed connection and returns nil: a connection's own
// error is discarded.
func (c *Client) Close() error {
	for _, v := range c.desc {
		_ = v.Close()
	}
	return nil
}
