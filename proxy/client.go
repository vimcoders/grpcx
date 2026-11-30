// Package proxy routes calls by service and method to the connection each
// service was dialed against: Dial builds one route per service descriptor,
// and every method a descriptor declares is forwarded to that route's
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

// endpoint is one route: the descriptor declaring the methods and the
// connection those methods are sent over. The embedded connection is what a
// matched call reaches.
type endpoint struct {
	grpc.ServiceDesc
	grpcx.ClientConnInterface
}

// Client is the router: it holds every route and matches a call against them in
// registration order. Invoke, RoundTrip and Close are defined here, so they
// never reach the embedded grpcx.ClientConnInterface, which is left nil; a call
// to NewStream is the exception and would land on that nil field. The zero
// value is usable: RegisterService adds routes to it.
type Client struct {
	endpoints []endpoint
	grpcx.ClientConnInterface
}

// RegisterService dials sd.ServiceName as the endpoint and records it as a route
// for sd. The dial happens now, so an unreachable endpoint is reported here
// rather than on the first call; opts configure every connection the same way.
// Routes are matched in registration order, and a failed dial leaves the routes
// added earlier alone — their connections stay open.
func (c *Client) RegisterService(sd grpc.ServiceDesc, opts ...Option) error {
	cc, err := grpcx.Dial(sd.ServiceName, opts...)
	if err != nil {
		return err
	}
	c.endpoints = append(c.endpoints, endpoint{
		ServiceDesc:         sd,
		ClientConnInterface: cc,
	})
	return nil
}

// RoundTrip forwards a framed call to the route whose descriptor declares the
// method named in the call options. The options are merged before matching, so
// a FullMethodName set by any CallOption counts. A call that names no method,
// and one no route declares, are both reported as Unimplemented.
func (c *Client) RoundTrip(ctx context.Context, b []byte, opts ...CallOption) (Buffer, error) {
	var opt api.CallOptions
	grpcx.Apply(&opt, opts...)
	for _, v := range c.endpoints {
		if ok := slices.ContainsFunc(v.Methods, func(e grpc.MethodDesc) bool {
			return path.Join("/", v.ServiceName, e.MethodName) == opt.FullMethodName
		}); !ok {
			continue
		}
		return v.RoundTrip(ctx, b, opts...)
	}
	return nil, status.Unimplemented.Err()
}

// Invoke forwards a unary call to the route whose descriptor declares
// fullMethodName. A method no route declares is reported as Unimplemented, the
// same way RoundTrip reports a framed miss.
func (c *Client) Invoke(ctx context.Context, fullMethodName string, req any, reply any, opts ...grpc.CallOption) error {
	for _, v := range c.endpoints {
		if ok := slices.ContainsFunc(v.Methods, func(e grpc.MethodDesc) bool {
			return path.Join("/", v.ServiceName, e.MethodName) == fullMethodName
		}); !ok {
			continue
		}
		return v.Invoke(ctx, fullMethodName, req, reply, opts...)
	}
	return status.Unimplemented.Err()
}

// Close closes every routed connection and returns nil: a connection's own
// error is discarded.
func (c *Client) Close() error {
	for _, v := range c.endpoints {
		_ = v.Close()
	}
	return nil
}
