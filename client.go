package grpcx

import (
	"context"
	"time"

	"github.com/vimcoders/grpcx/balancer"
	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/mem"
	"github.com/vimcoders/grpcx/transport"

	"google.golang.org/grpc"
)

// CallOption is transport.CallOption, re-exported so a caller that only relays
// bytes can configure a call without importing the transport package.
type CallOption = transport.CallOption

// CallOptions is transport.CallOptions, the value a caller builds to carry the
// method name, the service, the metadata pairs, the timeout, the stream id and
// the encoding name of a framed call.
type CallOptions = transport.CallOptions

// Buffer is mem.Buffer, the frame payload RoundTrip hands back and the right
// to free it.
type Buffer = mem.Buffer

// ClientConnInterface is the client-side connection: unary and framed calls,
// stream creation, and Close. It embeds grpc.ClientConnInterface, so the value
// DialContext returns is also the connection a unary interceptor forwards to.
type ClientConnInterface = transport.ClientConnInterface

// MergeCallOptions merges opts into dest in the order given, so a framed call
// can build its header from the same CallOption values a unary call takes. The
// merge is the transport's: each non-zero field of an option overrides what an
// earlier one put there, Metadatas accumulate, and FullMethodName and StreamID
// only fill empty slots, so a header that already carries either value keeps it.
// dest is filled as given: no default timeout or encoding is substituted here.
func MergeCallOptions(dest *api.CallOptions, opts ...CallOption) {
	transport.MergeCallOptions(dest, opts...)
}

// Option configures a client before it dials.
type Option func(c *client)

// WithCodec forwards transport.WithCodec. Applying that option registers an
// unpooled V1 adapter in the process-wide registry, replacing any same-name
// entry. It therefore affects every transport and server in the process; nil
// panics when the registry reads the codec name.
func WithCodec(codec encoding.Codec) Option {
	return func(c *client) {
		c.opts = append(c.opts, transport.WithCodec(codec))
	}
}

// WithUnaryClientInterceptor wraps every unary call with i. The default
// interceptor hands the call to the connection Invoke passes it.
func WithUnaryClientInterceptor(i UnaryClientInterceptor) Option {
	return func(c *client) {
		c.unaryInt = i
	}
}

// WithTimeout stores Options.timeout on each dialed transport. Current client
// RPCs do not read that field: unary calls use readTimeout or the caller's
// earlier deadline, and createStream adds no timeout of its own. The same
// transport option is used on servers as the fallback handler timeout. Zero
// restores the default.
func WithTimeout(d time.Duration) Option {
	return func(c *client) {
		c.opts = append(c.opts, transport.WithTimeout(d))
	}
}

// WithMaxStreams caps how many concurrent calls one connection may carry. Zero
// falls back to the transport default.
func WithMaxStreams(n uint32) Option {
	return func(c *client) {
		c.opts = append(c.opts, transport.WithMaxStreams(n))
	}
}

// client is the ClientConnInterface implementation: it holds the unary
// interceptor, transport options and balancer picker. WithCodec appends a
// transport option;
// applying it mutates the process-wide codec registry rather than client state.
// The picker's Close stops the keepalive loop, so the client has no cancel
// function of its own.
type client struct {
	balancer.Picker
	unaryInt UnaryClientInterceptor
	opts     []transport.Option
}

// DialContext builds a client for endpoint: it installs the default unary
// interceptor, applies the options, dials through the balancer under the
// caller's ctx and keeps the resulting picker.
func DialContext(ctx context.Context, endpoint string, opts ...Option) (ClientConnInterface, error) {
	c := client{
		unaryInt: func(ctx context.Context, method string, req, reply any, cc grpc.ClientConnInterface, opts ...grpc.CallOption) error {
			return cc.Invoke(ctx, method, req, reply, opts...)
		},
	}
	for _, o := range opts {
		o(&c)
	}
	picker, err := balancer.DialContext(ctx, endpoint, c.opts...)
	if err != nil {
		return nil, err
	}
	c.Picker = picker
	return &c, nil
}

// Dial connects to endpoint using the background context.
func Dial(endpoint string, opts ...Option) (ClientConnInterface, error) {
	return DialContext(context.Background(), endpoint, opts...)
}

// Invoke performs one unary call through the unary client interceptor.
func (c *client) Invoke(ctx context.Context, method string, req any, reply any, opts ...grpc.CallOption) error {
	cc, err := c.Pick(ctx, balancer.PickInfo{})
	if err != nil {
		return err
	}
	if err := c.unaryInt(ctx, method, req, reply, cc, opts...); err != nil {
		return err
	}
	return nil
}

// RoundTrip picks a backend and sends the framed payload through it.
//
// The pick carries no method name: backends come from the K8s Service or DNS,
// so every endpoint is equally eligible, and the method only travels as frame
// content. The reply comes back as the bytes the backend wrote; how to
// interpret them is the caller's business.
func (c *client) RoundTrip(ctx context.Context, method string, b []byte, opts ...CallOption) (Buffer, error) {
	cc, err := c.Pick(ctx, balancer.PickInfo{})
	if err != nil {
		return nil, err
	}
	return cc.RoundTrip(ctx, method, b, opts...)
}

// NewStream picks a backend and delegates stream creation to it. There is no
// stream client interceptor: ctx, desc, method and opts reach the selected
// transport unchanged. The transport decides which descriptor shapes it
// supports and reports codes.Unimplemented for the ones it does not.
func (c *client) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	cc, err := c.Pick(ctx, balancer.PickInfo{})
	if err != nil {
		return nil, err
	}
	return cc.NewStream(ctx, desc, method, opts...)
}

// Close closes the picker, which cancels the balancer's keepalive context. It
// does not directly close the backend transports: each receive loop retains
// ownership of its connection and exits when that connection ends. Close returns
// without waiting for those loops.
func (c *client) Close() error {
	return c.Picker.Close()
}
