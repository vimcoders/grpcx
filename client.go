package grpcx

import (
	"context"
	"io"
	"time"

	"github.com/vimcoders/grpcx/balancer"
	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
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

// Buffer is transport.Buffer, the frame payload RoundTrip hands back and the
// right to free it.
type Buffer = transport.Buffer

// MergeCallOptions merges opts into opt in the order given, so a framed call can build its
// header from the same CallOption values a unary call takes. The merge is the
// transport's: each non-zero field of an option overrides what an earlier one
// put there, Metadatas accumulate, and StreamID only fills an empty slot, so a
// header that already carries an id keeps it. opt is filled as given: no
// default timeout or encoding is substituted here.
func MergeCallOptions(dest *api.CallOptions, opts ...CallOption) {
	transport.MergeCallOptions(dest, opts...)
}

// ClientConnInterface is the client-side connection: unary and framed calls
// plus Close.
type ClientConnInterface interface {
	grpc.ClientConnInterface
	RoundTrip(context.Context, []byte, ...CallOption) (Buffer, error)
	io.Closer
}

// Option configures a client before it dials.
type Option func(c *client)

// WithCodec forwards transport.WithCodec, which appends the codec to the
// transport registry under its own Name(), wrapped so it never hands out bytes
// from the frame pool. A client resolves codecs by the built-in name only: Invoke
// and RoundTrip marshal the body and the request header through the first
// registry entry named encoding.Name, so a codec registered under any other name
// is never used on the client side, while the server consults it for a request
// whose header names that subtype and, under encoding.Name, for every reply
// header it writes. Registering a codec as "proto" therefore
// replaces the built-in body and request-header format for outgoing calls while
// the receive loop still decodes reply headers with the built-in protobuf codec,
// so register under encoding.Name only when the wire format stays protobuf. A
// nil codec is stored as given, so a value that reaches it panics on the call
// through the nil interface.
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

// WithTimeout stores the per-call timeout on the transport options. Only Ping
// reads it, capping it at the keepalive period; a call is bounded by the
// caller's context deadline and, additionally, by the transport's read
// timeout. Zero leaves the default in place.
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

// WithBufSize sets the send buffer threshold in bytes, capped by the transport
// at its default maximum. The value is stored as given, so a non-positive n
// leaves batching off — the default — and turns it off again when it was on.
//
// With batching on, the bytes handed to RoundTrip are queued by reference until
// the connection flushes them: the caller must neither change them nor free the
// buffer holding them before that flush.
func WithBufSize(n int) Option {
	return func(c *client) {
		c.opts = append(c.opts, transport.WithBufSize(n))
	}
}

// client is the ClientConnInterface implementation: it holds the unary
// interceptor, the transport options and the balancer picker. It has no codec
// field of its own — WithCodec only appends a transport option, and each dialed
// transport builds its own Codec. The picker's Close is what stops the
// keepalive loop, so the client keeps no cancel function of its own.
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
		unaryInt: func(ctx context.Context, method string, req, reply any, invoke grpc.ClientConnInterface, opts ...grpc.CallOption) error {
			return invoke.Invoke(ctx, method, req, reply, opts...)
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
	rt, err := c.Pick(ctx, balancer.PickInfo{})
	if err != nil {
		return err
	}
	if err := c.unaryInt(ctx, method, req, reply, rt, opts...); err != nil {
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
func (c *client) RoundTrip(ctx context.Context, b []byte, opts ...CallOption) (Buffer, error) {
	rt, err := c.Pick(ctx, balancer.PickInfo{})
	if err != nil {
		return nil, err
	}
	return rt.RoundTrip(ctx, b, opts...)
}

// NewStream rejects every streaming call with codes.Unimplemented: grpcx
// carries unary calls only and offers no stream client interceptor, so there is
// no handler to hand the call to. desc, method and opts are ignored.
func (c *client) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Unimplemented.Err()
}

// Close closes the picker, which cancels the balancer's context. The keepalive
// loop returns on that cancel and empties the pool, but it does not close the
// backend transports: each one is closed by its own receive loop once the read
// deadline fires.
//
// Close therefore returns without blocking, and the fds are released a read
// time later — defaultReadTimeout, three keepalive periods.
func (c *client) Close() error {
	return c.Picker.Close()
}
