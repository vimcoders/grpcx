package transport

import (
	"cmp"
	"context"
	"net"
	"path"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"github.com/vimcoders/grpcx/encoding"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// ServerOption configures a ServerOptions.
type ServerOption func(c *ServerOptions)

// ServerOptions holds the options for a grpcx server: the registered service
// descriptor and implementation, the unary interceptor and the transport
// Options shared with the client side, including the codec registry that
// encodes replies and decodes requests.
//
// The registry holds the entries WithServerCodec appended plus the built-in one
// DefaultServerOptions appends last, so the built-in entry's shape is settled by
// the final batching threshold: emptyCodec when batching is on, defaultCodec
// when it is off. A handler resolves its codec from the request header's
// content-subtype, so a call that names an entry the server does not have fails
// rather than decoding with another wire format.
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
	streams   map[uint32]*serverStream
}

// DefaultServerOptions returns a fresh ServerOptions for every call: the
// standard transport options, a pass-through unary interceptor, an empty service
// descriptor and a registry holding the built-in codec entry. opts run first and
// the entry is appended last, so the batching threshold every option wrote is
// already final when defaultCodec picks its shape. It is a function
// rather than a package variable so each server owns its own registry.
func DefaultServerOptions(opts ...ServerOption) ServerOptions {
	st := ServerOptions{
		Options: DefaultOptions(),
		unaryInt: func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (reply any, err error) {
			return handler(ctx, req)
		},
		streamInt: func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			return handler(srv, stream)
		},
		streams: make(map[uint32]*serverStream),
		desc:    &grpc.ServiceDesc{},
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
// with the same unpooled wrapping WithCodec applies. The built-in entry keeps
// its own name, so c only takes effect for a request whose header names
// c.Name().
//
// The request header is decoded with the entry registered under encoding.Name,
// never with c: the header is the frame that says which codec the body needs,
// so it cannot itself depend on that answer. The reply is written the other way
// round: sender.send encodes the reply header with the entry registered under
// encoding.Name and only the reply body with the subtype the request named, and
// it copies that subtype into the reply header rather than rewriting it.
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

// WithServerWriteTimeout sets how long the server waits for a write to flush
// before failing the call. Handle passes it to the frame channel of every
// accepted connection; both the synchronous write and the batched flush arm
// the deadline themselves. Zero falls back to defaultWriteTimeout.
func WithServerWriteTimeout(d time.Duration) ServerOption {
	return func(so *ServerOptions) {
		WithWriteTimeout(d)(&so.Options)
	}
}

// WithServerBufSize applies WithBufSize to the options the built-in codec entry
// is derived from. The entry itself is appended by DefaultServerOptions after
// every option has run, so this option only sets the threshold: emptyCodec when
// it ends up positive, defaultCodec otherwise.
//
// With batching on, emptyCodec keeps every reply — including the reply header and
// a proto.Message body — out of the frame pool, so sender.send can free its
// buffers when it returns without recycling bytes that are still queued for the
// flush. With batching off, defaultCodec puts proto messages in pool buffers.
//
// WithBufSize stores n as given, but a negative n is dropped before it runs, so
// the threshold keeps whatever earlier options left, which is zero unless
// another option set it.
func WithServerBufSize(n int) ServerOption {
	return func(so *ServerOptions) {
		if n < 0 {
			return
		}
		WithBufSize(n)(&so.Options)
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
// built from bufsize, readTimeout and writeTimeout only; the codec registry
// stays with the options, and interceptor resolves each call's codec from the
// request header before handing it to the handler.
//
// One call at a time is by design: the wire is a single length-prefixed frame
// stream per connection, so reads cannot run in parallel without risking a
// frame boundary. Concurrency comes from connections instead — the K8s Service
// in front of the pods fans requests out across them.
func (so *ServerOptions) Handle(ctx context.Context, c net.Conn) error {
	// The request header codec is the built-in one, not a registry lookup: a
	// header is always protobuf, and only the body it announces may use the
	// subtype's entry, which defaultMethodHandler.Handle resolves later.
	codec := &defaultCodec{}
	ch := newChannel(c, WithBufSize(so.bufsize), WithReadTimeout(so.readTimeout), WithWriteTimeout(so.writeTimeout))
	defer func() { _ = ch.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = ch.Close() })
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return status.Canceled.Err()
		default:
			if err := so.interceptor(ctx, ch, codec); err != nil {
				return err
			}
		}
	}
}

// interceptor reads one request off the channel, resolves the target method from
// the header, and dispatches to the matching unary handler: it reads the payload
// frame itself and hands the buffer to defaultMethodHandler.Handle, then writes
// the reply the handler returned.
//
// A request that does not resolve to a registered unary method — an unknown
// name, or a stream method, which grpcx does not serve — is answered with
// codes.Unimplemented and the requested method path in the description. The
// lookup walks the method table and compares with path.Join each entry, so it is
// linear per request.
//
// The request header is decoded with the built-in protobuf codec Handle hands
// in, never with a registry lookup: a header is always protobuf. The body codec
// is resolved later, from the header's content-subtype, by
// defaultMethodHandler.Handle.
//
// The answer still goes through the same reply path as a success. An empty
// request subtype is normalized to encoding.Name in the reply options, so the
// reply header always names the body format. A subtype this registry does not
// hold fails the encode before anything is written; the error then travels back
// to Handle, which ends the connection, and the caller waits for its read
// deadline instead of reading a code.
func (so *ServerOptions) interceptor(ctx context.Context, ch Channel, codec Codec) error {
	opt, err := decodeCallOptions(ch, codec)
	if err != nil {
		return err
	}
	for _, v := range so.desc.Streams {
		if opt.FullMethodName != path.Join("/", so.desc.ServiceName, v.StreamName) {
			continue
		}
		if _, ok := so.streams[opt.StreamID]; ok {
			delete(so.streams, opt.StreamID)
			return nil
		}
		d := defaultStreamHandler{}
		so.streams[opt.StreamID] = d.Handle(ctx, &grpc.StreamServerInfo{})
		return nil
	}
	if s, ok := so.streams[opt.StreamID]; ok {
		return s.Handle(ctx, ch, WithCallOptions(opt))
	}
	b, err := ch.Recv()
	if err != nil {
		return err
	}
	defer b.Free()
	s := sender{Options: so.Options, Sender: ch}
	encodingName := cmp.Or(opt.EncodingName, encoding.Name)
	info := &CallOptions{
		Code:         uint32(codes.OK),
		StreamID:     opt.StreamID,
		EncodingName: encodingName,
	}
	for _, v := range so.desc.Methods {
		if opt.FullMethodName != path.Join("/", so.desc.ServiceName, v.MethodName) {
			continue
		}
		d := &defaultMethodHandler{
			imp:      so.imp,
			Options:  so.Options,
			unaryInt: so.unaryInt,
			Handler:  v.Handler,
		}
		reply, err := d.Handle(ctx, b, WithCallOptions(opt))
		if err != nil {
			info.Code, info.Desc = uint32(status.Code(err)), status.Convert(err).Message()
			return s.send(&api.Empty{}, info)
		}
		return s.send(reply, info)
	}
	info.Code, info.Desc = uint32(codes.Unimplemented), opt.FullMethodName
	return s.send(&api.Empty{}, info)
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
