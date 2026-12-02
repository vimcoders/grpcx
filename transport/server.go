package transport

import (
	"context"
	"net"
	"path"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"github.com/vimcoders/grpcx/encoding"

	"google.golang.org/grpc"
)

// ServerOption configures a ServerOptions.
type ServerOption func(c *ServerOptions)

// ServerOptions holds the options for a grpcx server: the registered service
// descriptor and implementation, the unary interceptor and the transport
// Options shared with the client side, including the codec registry that
// encodes replies and decodes requests.
//
// The registry holds the entries WithServerCodec appended plus the built-in
// defaultCodec DefaultServerOptions appends last, which is always the pooled
// protobuf entry. A handler resolves its codec from the request header's
// content-subtype, so a call that names an entry the server does not have fails
// rather than decoding with another wire format; a caller entry registered
// under encoding.Name comes before the built-in one and wins the lookup.
//
// ServerOptions also implements Handler, which is what serves each accepted
// connection. The built-in handler answers unary methods only, so there is no
// stream interceptor to configure.
type ServerOptions struct {
	Options
	desc      *grpc.ServiceDesc
	imp       any
	unaryInt  grpc.UnaryServerInterceptor
	streamInt grpc.StreamServerInterceptor
}

// DefaultServerOptions returns a fresh ServerOptions for every call: the
// standard transport options, a pass-through unary interceptor, an empty service
// descriptor and a registry holding the built-in codec entry. opts run first and
// the entry is appended last, so a caller entry registered under encoding.Name
// is resolved before it. It is a function rather than a package variable so
// each server owns its own registry.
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

// WithServerCodec registers c as another entry in the server's codec registry,
// with the same unpooled wrapping WithCodec applies. Ordinarily c handles request
// and reply bodies whose content-subtype is c.Name(). If c claims encoding.Name,
// first-match lookup also makes it the codec for request and reply headers and
// for bodies that use the default subtype.
//
// Handle resolves the request-header codec from encoding.Name before reading a
// call, and sender.send resolves the reply-header codec from the same name. The
// request body uses the subtype named by its header; the reply body copies that
// subtype, with an empty request subtype normalized to encoding.Name.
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
	// Resolve the request-header codec once from the registry. A caller entry
	// under encoding.Name overrides the built-in protobuf codec and must be able
	// to decode api.CallOptions. The body codec is resolved later from the
	// content-subtype carried by that decoded header.
	ch := newChannel(c, WithReadTimeout(so.readTimeout), WithWriteTimeout(so.writeTimeout))
	defer func() { _ = ch.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = ch.Close() })
	defer stop()
	interceptor := &interceptor{
		ServerOptions: so,
		Sender:        ch,
		Codec:         so.defaultCodec(),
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

type interceptor struct {
	ServerOptions
	Codec
	Sender
}

// interceptor reads one request off the channel, resolves the target method from
// the header, and dispatches to the matching unary handler: it reads the payload
// frame itself and hands the buffer to defaultUnaryHandler.Handle, then writes
// the reply the handler returned.
//
// A request that does not resolve to a registered unary method — an unknown
// name, or a stream method, which grpcx does not serve — is answered with
// codes.Unimplemented and the requested method path in the description. The
// lookup walks the method table and compares with path.Join each entry, so it is
// linear per request.
//
// Handle resolves the request-header codec from encoding.Name and passes it in.
// The default registry supplies the built-in protobuf codec; a caller entry that
// claims encoding.Name is used instead and must decode api.CallOptions. The body
// codec is resolved later, from the decoded header's content-subtype, by
// defaultUnaryHandler.Handle.
//
// The answer still goes through the same reply path as a success. An empty
// request subtype is normalized to encoding.Name in the reply options, so the
// reply header always names the body format. A subtype this registry does not
// hold fails the encode before anything is written; the error then travels back
// to Handle, which ends the connection, and the caller waits for its read
// deadline instead of reading a code.
func (i *interceptor) interceptor(ctx context.Context, recv Recver) error {
	opts, err := decodeCallOptions(recv, i.Codec)
	if err != nil {
		return err
	}
	for _, v := range i.desc.Streams {
		if opts.FullMethodName != path.Join("/", i.desc.ServiceName, v.StreamName) {
			continue
		}
		d := defaultStreamHandler{}
		return d.Handle(ctx, recv, opts)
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
		return i.send(reply, info)
	}
	d := defaultEmptyHandler{}
	reply, info, err := d.Handle(ctx, recv, opts)
	if err != nil {
		return err
	}
	return i.send(reply, info)
}

func (i *interceptor) send(m any, opts ...CallOption) error {
	opt := api.CallOptions{}
	for _, v := range opts {
		v.apply(&opt)
	}
	hcodec, err := i.GetCodec(encoding.Name)
	if err != nil {
		return err
	}
	codec, err := i.GetCodec(opt.EncodingName)
	if err != nil {
		return err
	}
	h, err := hcodec.Marshal(&opt)
	if err != nil {
		return err
	}
	defer h.Free()
	b, err := codec.Marshal(m)
	if err != nil {
		return err
	}
	defer b.Free()
	return i.Sender.Send(h.ReadOnlyData(), b.ReadOnlyData())
}
