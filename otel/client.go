// Package otel adds OpenTelemetry context propagation to grpcx's service router.
// Client.Invoke and Client.RoundTrip inject W3C TraceContext into grpcx metadata
// before forwarding a matched call. NewStream forwards without injection, while
// WithUnaryServerInterceptor extracts remote context and starts a handler span.
package otel

import (
	"context"
	"path"
	"slices"

	"github.com/vimcoders/grpcx"
	"github.com/vimcoders/grpcx/status"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/grpc"
)

// Option is grpcx.Option, re-exported so a route can be dialed without
// importing the root package.
type Option = grpcx.Option

// CallOption is grpcx.CallOption, re-exported for the framed path.
type CallOption = grpcx.CallOption

// Buffer is grpcx.Buffer, one frame payload and the right to free it.
type Buffer = grpcx.Buffer

// desc is one private route: a service name, its declared method names and the
// backend connection used for calls that match both.
type desc struct {
	name    string
	methods []string
	cc      grpcx.RoundTripper
}

// Client routes calls by service and method in registration order. Matched
// Invoke and RoundTrip calls carry an injected W3C TraceContext; NewStream and
// calls that match no route do not inject. The zero value is usable: it accepts
// registrations, returns Unimplemented before any route exists, and closes
// without delegating to a nil connection.
type Client struct {
	desc []desc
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
	var d []string
	for _, v := range sd.Methods {
		d = append(d, v.MethodName)
	}
	c.desc = append(c.desc, desc{
		cc:      cc,
		methods: d,
		name:    sd.ServiceName,
	})
	return nil
}

// RoundTrip first matches both the service and method extracted from method. If
// that pass misses, it matches only the final path segment, even when the input
// contained an unknown service; the forwarded method argument is then rewritten
// to the canonical "/matched-service/method" path while opts pass through
// unchanged. Ambiguous bare or unknown-service calls resolve by registration
// order. Empty and unknown methods return Unimplemented without injection.
//
// A matched call injects W3C TraceContext into a clone of the grpcx metadata
// before forwarding. Existing non-trace entries are retained, trace propagation
// fields follow the propagator's replacement rules, and the parent map is not
// modified.
func (c *Client) RoundTrip(ctx context.Context, method string, b []byte, opts ...CallOption) (Buffer, error) {
	_, m := path.Split(method)
	_, n := path.Split(path.Dir(method))
	for _, v := range c.desc {
		if v.name != n {
			continue
		}
		if ok := slices.Contains(v.methods, m); !ok {
			continue
		}
		childCtx := inject(ctx, &propagation.TraceContext{})
		return v.cc.RoundTrip(childCtx, method, b, opts...)
	}
	for _, v := range c.desc {
		if ok := slices.Contains(v.methods, m); !ok {
			continue
		}
		childCtx := inject(ctx, &propagation.TraceContext{})
		return v.cc.RoundTrip(childCtx, path.Join("/", v.name, m), b, opts...)
	}
	return nil, status.Unimplemented.Err()
}

// Invoke forwards a unary call to the route whose descriptor declares
// fullMethodName, which must be the canonical "/service/method" form: unlike
// RoundTrip there is no bare-method fallback, so a name without a service prefix
// never matches. A method no route declares is reported as Unimplemented without
// injection. A matched call injects W3C TraceContext into a clone of the grpcx
// metadata before forwarding. Existing non-trace entries are retained, trace
// propagation fields follow the propagator's replacement rules, and the parent
// map is not modified.
func (c *Client) Invoke(ctx context.Context, method string, req any, reply any, opts ...grpc.CallOption) error {
	_, m := path.Split(method)
	_, n := path.Split(path.Dir(method))
	for _, v := range c.desc {
		if v.name != n {
			continue
		}
		if ok := slices.Contains(v.methods, m); !ok {
			continue
		}
		childCtx := inject(ctx, &propagation.TraceContext{})
		return v.cc.Invoke(childCtx, method, req, reply, opts...)
	}
	return status.Unimplemented.Err()
}

// NewStream forwards a stream request to the route whose descriptor declares
// method, matched in the canonical "/service/method" form. It is not a blanket
// rejection: the selected connection decides which descriptor shapes it
// supports (the transport rejects server streams), and a method no route
// declares is reported as Unimplemented. NewStream forwards ctx unchanged and
// does not inject TraceContext metadata.
func (c *Client) NewStream(ctx context.Context, sd *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	_, m := path.Split(method)
	_, n := path.Split(path.Dir(method))
	for _, v := range c.desc {
		if v.name != n {
			continue
		}
		if ok := slices.Contains(v.methods, m); !ok {
			continue
		}
		return v.cc.NewStream(ctx, sd, method, opts...)
	}
	return nil, status.Unimplemented.Err()
}

// Close closes every routed connection and returns nil: a connection's own
// error is discarded.
func (c *Client) Close() error {
	for _, v := range c.desc {
		_ = v.cc.Close()
	}
	return nil
}
