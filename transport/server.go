package transport

import (
	"context"
	"net"
	"path"
	"time"

	"github.com/vimcoders/grpcx/status"

	"github.com/vimcoders/grpcx/encoding"

	"google.golang.org/grpc"
)

// ServerOption configures a ServerOptions.
type ServerOption func(c *ServerOptions)

// ServerOptions holds the registered service descriptor and implementation,
// unary interceptor, reserved stream interceptor and transport Options. The
// registry contains WithServerCodec entries followed by the built-in pooled
// protobuf codec; first-match lookup lets a caller codec claim encoding.Name.
//
// ServerOptions implements Handler. Dispatch currently walks desc.Methods only,
// so stream methods still receive codes.Unimplemented and streamInt is not
// invoked. Request headers are always decoded by a fresh built-in defaultCodec;
// the registry selects body codecs and sender's reply-header codec.
type ServerOptions struct {
	Options
	desc      *grpc.ServiceDesc
	imp       any
	unaryInt  grpc.UnaryServerInterceptor
	streamInt grpc.StreamServerInterceptor
}

// DefaultServerOptions returns an independent ServerOptions with default
// transport settings, pass-through unary and stream interceptors, an empty
// service descriptor and the built-in codec appended last. The stream
// interceptor is reserved: current dispatch never calls it. A caller codec
// registered under encoding.Name precedes the built-in entry for body and
// reply-header lookup, but not for request-header decoding.
func DefaultServerOptions(opts ...ServerOption) ServerOptions {
	st := ServerOptions{
		Options: DefaultOptions(),
		unaryInt: func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (reply any, err error) {
			return handler(ctx, req)
		},
		streamInt: func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			return handler(srv, stream)
		},
		desc: &grpc.ServiceDesc{},
	}
	for _, v := range opts {
		v(&st)
	}
	codec := st.defaultCodec()
	st.registeredCodecs = append(st.registeredCodecs, codec)
	return st
}

// UnaryServerInterceptor sets the interceptor that wraps every unary call,
// receiving the server implementation, the request, the call info and the
// handler to invoke.
func UnaryServerInterceptor(interceptor grpc.UnaryServerInterceptor) ServerOption {
	return func(so *ServerOptions) {
		so.unaryInt = interceptor
	}
}

// RegisterService registers the service descriptor and its implementation.
// nil arguments are ignored so an already registered service is kept.
func RegisterService(sd *grpc.ServiceDesc, ss any) ServerOption {
	return func(so *ServerOptions) {
		if sd != nil {
			so.desc = sd
		}
		if ss != nil {
			so.imp = ss
		}
	}
}

// WithServerCodec appends c to the server's unpooled body/reply codec registry.
// A request body uses the header's content-subtype, with an empty subtype
// normalized to encoding.Name; the reply body uses that same normalized name.
// If c claims encoding.Name, first-match lookup also selects it for reply
// headers. Request headers are the exception: Handle always decodes them with
// the built-in defaultCodec, regardless of this registry.
func WithServerCodec(c encoding.Codec) ServerOption {
	return func(so *ServerOptions) {
		WithCodec(c)(&so.Options)
	}
}

// WithServerReadTimeout sets how long the server waits for the next frame
// before giving up on the connection. Handle passes it to the frame channel of
// every accepted connection, where it arms the header read; the payload read
// shares that deadline. Zero falls back to defaultReadTimeout.
func WithServerReadTimeout(d time.Duration) ServerOption {
	return func(so *ServerOptions) {
		WithReadTimeout(d)(&so.Options)
	}
}

// WithServerWriteTimeout sets how long the server waits for a write to complete
// before failing the call. Handle passes it to the frame channel of every
// accepted connection, where Send arms the deadline on every write.
// Zero falls back to defaultWriteTimeout.
func WithServerWriteTimeout(d time.Duration) ServerOption {
	return func(so *ServerOptions) {
		WithWriteTimeout(d)(&so.Options)
	}
}

// WithServerTimeout sets the fallback deadline for a call whose header names no
// timeout. The option only stores the value; Handle applies it under the
// defaultTimeout ceiling, so a value above that never lets a handler run longer,
// and zero falls through to the ceiling at use time.
func WithServerTimeout(d time.Duration) ServerOption {
	return func(so *ServerOptions) {
		WithTimeout(d)(&so.Options)
	}
}

// Handle serves the connection until it breaks: it wraps the connection in a
// channel and dispatches one call at a time through interceptor. The channel is
// built from readTimeout and writeTimeout only; the codec registry stays with
// the options, and interceptor resolves each call's body codec from the request
// header before handing it to the handler.
//
// One call at a time is by design: the wire is a single length-prefixed frame
// stream per connection, so reads cannot run in parallel without risking a
// frame boundary. Concurrency comes from connections instead — the K8s Service
// in front of the pods fans requests out across them.
func (so ServerOptions) Handle(ctx context.Context, c net.Conn) error {
	// Request headers always use the built-in protobuf codec, independently of
	// the registry. Body and reply-header codecs are resolved later through
	// ServerOptions and sender.
	ch := newChannel(c, WithReadTimeout(so.readTimeout), WithWriteTimeout(so.writeTimeout))
	defer func() { _ = ch.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = ch.Close() })
	defer stop()
	interceptor := &interceptor{
		Sender:   ch,
		desc:     so.desc,
		imp:      so.imp,
		unaryInt: so.unaryInt,
		Options:  so.Options,
		Codec:    so.defaultCodec(),
	}
	for {
		select {
		case <-ctx.Done():
			return status.Canceled.Err()
		default:
			if err := interceptor.interceptor(ctx, ch); err != nil {
				return err
			}
		}
	}
}

// RegisterService records the service description and implementation the
// connection serves. A server holds one service: a later registration replaces
// the earlier one, because the dispatch table has a single entry.
func (so *ServerOptions) RegisterService(sd *grpc.ServiceDesc, ss any) {
	if sd != nil {
		so.desc = sd
	}
	if ss != nil {
		so.imp = ss
	}
}

// interceptor is the per-connection dispatcher. Handle builds one with the
// connection's sender, the registered service and the transport options, then
// feeds it every request frame until the connection ends.
type interceptor struct {
	Codec
	Options
	Sender
	desc     *grpc.ServiceDesc
	imp      any
	unaryInt grpc.UnaryServerInterceptor
}

// interceptor reads one request header and dispatches by full method path. A
// matching unary method is handled by defaultUnaryHandler; every other path,
// including a stream method, is consumed by defaultEmptyHandler and answered
// with codes.Unimplemented. The selected handler reads and frees the payload.
//
// Codec is the request-header decoder installed by Handle, currently always the
// built-in defaultCodec. Body lookup occurs in defaultUnaryHandler through the
// registry. Both success and handler failure are returned as response options
// and sent as a header/Empty-or-reply pair; sender errors propagate to Handle.
// An unknown body subtype therefore produces codes.InvalidArgument on the wire,
// while a body that fails to decode is a plain handler error and becomes
// codes.Unknown; neither is a connection-level dispatch error.
func (i *interceptor) interceptor(ctx context.Context, recv Recver) error {
	opts, err := decodeCallOptions(recv, i.Codec)
	if err != nil {
		return err
	}
	for _, v := range i.desc.Methods {
		if opts.FullMethodName != path.Join("/", i.desc.ServiceName, v.MethodName) {
			continue
		}
		d := defaultUnaryHandler{
			imp:      i.imp,
			Options:  i.Options,
			unaryInt: i.unaryInt,
			Handler:  v.Handler,
		}
		reply, info, err := d.Handle(ctx, recv, opts)
		if err != nil {
			return err
		}
		s := sender{Options: i.Options, Sender: i.Sender}
		return s.send(reply, info)
	}
	d := defaultEmptyHandler{}
	reply, info, err := d.Handle(ctx, recv, opts)
	if err != nil {
		return err
	}
	s := sender{Options: i.Options, Sender: i.Sender}
	return s.send(reply, info)
}
