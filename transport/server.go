package transport

import (
	"cmp"
	"context"
	"net"
	"path"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"

	"github.com/vimcoders/grpcx/encoding"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// ServerOption configures a ServerOptions.
type ServerOption func(c *ServerOptions)

// ServerOptions holds registered services, unary and reserved stream
// interceptors, and transport Options. Services are dispatched in registration
// order. DefaultOptions installs the built-in proto codec first and custom
// codecs append after it; first-match lookup therefore keeps encoding.Name on
// the built-in entry while making other content-subtypes available.
//
// Dispatch currently handles unary Methods only. streamInt is reserved and never
// invoked. Request headers always use defaultCodec; body and reply-header codecs
// are resolved through Options.
type ServerOptions struct {
	Options
	desc      []ServiceDesc
	unaryInt  grpc.UnaryServerInterceptor
	streamInt grpc.StreamServerInterceptor
}

// DefaultServerOptions returns independent default transport options,
// pass-through unary and stream interceptors and the built-in health service.
// Application services are added by RegisterService. The stream interceptor is
// reserved and current dispatch never calls it. The built-in proto codec comes
// from DefaultOptions before caller codecs are appended.
func DefaultServerOptions(opts ...ServerOption) ServerOptions {
	st := ServerOptions{
		Options: DefaultOptions(),
		unaryInt: func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (reply any, err error) {
			return handler(ctx, req)
		},
		streamInt: func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			return handler(srv, stream)
		},
	}
	for _, v := range opts {
		v(&st)
	}
	st.RegisterService(&api.HealthService_ServiceDesc, &defaultHealthHandler{})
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

// RegisterService returns an option that appends the service descriptor and its
// implementation to the server's dispatch table.
func RegisterService(sd *grpc.ServiceDesc, ss any) ServerOption {
	return func(so *ServerOptions) {
		so.RegisterService(sd, ss)
	}
}

// WithServerCodec appends an unpooled body codec. Empty request subtypes
// normalize to encoding.Name and replies reuse the normalized name. The built-in
// proto entry is already first in DefaultOptions, so a custom codec named proto
// stays shadowed for both bodies and reply headers. Request headers always use
// the built-in defaultCodec independently of this registry.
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

// Handle serves one connection through the framing channel and per-connection
// interceptor. Its dispatch table contains the services already accumulated in
// so.desc, including the health service installed by DefaultServerOptions. The
// channel uses readTimeout and writeTimeout; body codecs come from Options.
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
	i := &interceptor{
		Sender:  ch,
		Options: so.Options,
		Codec:   &defaultCodec{},
		desc:    so.desc,
	}
	for {
		select {
		case <-ctx.Done():
			return status.Canceled.Err()
		default:
			if err := i.interceptor(ctx, ch); err != nil {
				return err
			}
		}
	}
}

// RegisterService appends a service description and implementation to the
// dispatch table. Registrations accumulate; lookup uses the first service that
// declares the requested method path.
func (so *ServerOptions) RegisterService(sd *grpc.ServiceDesc, srv any) {
	desc := ServiceDesc{
		srv:       srv,
		Options:   so.Options,
		unaryInt:  so.unaryInt,
		streamInt: so.streamInt,
		name:      sd.ServiceName,
	}
	desc.methods = append(desc.methods, sd.Methods...)
	desc.streams = append(desc.streams, sd.Streams...)
	so.desc = append(so.desc, desc)
}

// interceptor is the per-connection dispatcher. Handle builds one with the
// connection's sender, all registered services and the transport options, then
// feeds it every request frame until the connection ends.
type interceptor struct {
	Codec
	Options
	Sender
	desc []ServiceDesc
	// streams map[uint32]AwakeCloser
}

// interceptor reads one request header and dispatches by full method path. A
// matching unary method is handled by defaultUnaryHandler; every other path,
// including a stream method, is consumed by defaultEmptyHandler and answered
// with codes.Unimplemented. The selected handler reads and frees the payload.
//
// Codec is the request-header decoder installed by Handle, currently always the
// built-in defaultCodec. Body lookup occurs in defaultUnaryHandler through the
// registry. Success and handler failure are returned as response options and
// sent as a header/Empty-or-reply pair; sender errors propagate to Handle. An
// unknown body subtype is marked InvalidArgument by the handler, but the reply
// preserves that subtype: sender's body-codec lookup then fails with
// Unimplemented before writing a response. A body that fails to decode is a
// plain handler error and becomes codes.Unknown on the wire.
func (i *interceptor) interceptor(ctx context.Context, recv Recver) error {
	opts, err := decodeCallOptions(recv, i.Codec)
	if err != nil {
		return err
	}
	// if s, ok := i.streams[opts.StreamID]; ok {
	// 	s.Awake(ctx, recv, nil)
	// 	return nil
	// }
	// for _, v := range i.desc {
	// 	if v.name != n {
	// 		continue
	// 	}
	// 	stream, err := v.createStream(ctx, opts)
	// 	if err != nil {
	// 		return err
	// 	}
	// 	if stream != nil {
	// 		i.streams[opts.StreamID] = stream
	// 		return nil
	// 	}
	// }
	s := sender{
		Options: i.Options,
		Sender:  i.Sender,
	}
	_, n := path.Split(path.Dir(opts.FullMethodName))
	for _, v := range i.desc {
		if v.name != n {
			continue
		}
		reply, info, err := v.Handle(ctx, recv, opts)
		if err != nil {
			return err
		}
		return s.send(reply, info)
	}
	sd := ServiceDesc{}
	reply, info, err := sd.Handle(ctx, recv, opts)
	if err != nil {
		return err
	}
	return s.send(reply, info)
}

// ServiceDesc stores full method paths, their handlers and the implementation
// passed to each handler.
type ServiceDesc struct {
	Options
	srv       any
	name      string
	methods   []grpc.MethodDesc
	streams   []grpc.StreamDesc
	unaryInt  grpc.UnaryServerInterceptor
	streamInt grpc.StreamServerInterceptor
}

// func (sd ServiceDesc) createStream(_ context.Context, _ *api.CallOptions) (AwakeCloser, error) {
// 	return nil, nil
// }

func (sd ServiceDesc) Handle(ctx context.Context, recv Recver, opts *api.CallOptions) (any, CallOption, error) {
	// The reply header carries the request's stream id and content-subtype: the id
	// puts the answer on the stream that asked, and the subtype lets the peer decode
	// the body with the entry it chose. Code and Desc are left for a status this
	// request does not name yet: zero is codes.OK.
	b, err := recv.Recv()
	if err != nil {
		return nil, nil, err
	}
	defer b.Free()
	encodingName := cmp.Or(opts.EncodingName, encoding.Name)
	info := &CallOptions{
		Code:           uint32(codes.OK),
		StreamID:       opts.StreamID,
		EncodingName:   encodingName,
		FullMethodName: opts.FullMethodName,
	}
	metadatas, err := metadata.ParsePairs(opts.Metadatas...)
	if err != nil {
		info.Code, info.Desc = uint32(codes.InvalidArgument), err.Error()
		return &api.Empty{}, info, nil
	}
	timeout := min(cmp.Or(time.Duration(opts.Timeout)*time.Millisecond, sd.timeout, defaultTimeout), defaultTimeout)
	timeoutCtx, cancel := context.WithTimeout(metadata.WithMetadata(ctx, metadatas), timeout)
	defer cancel()
	// encodingName already replaces an empty subtype with encoding.Name. A miss
	// becomes InvalidArgument in the reply options and the payload is freed. The
	// dispatcher still cannot send that reply with the same unknown subtype.
	codec, err := sd.GetCodec(encodingName)
	if err != nil {
		info.Code, info.Desc = uint32(codes.InvalidArgument), err.Error()
		return &api.Empty{}, info, nil
	}
	_, method := path.Split(opts.FullMethodName)
	for _, v := range sd.methods {
		if v.MethodName != method {
			continue
		}
		dec := func(in any) error { return codec.Unmarshal(b, in) }
		reply, err := v.Handler(sd.srv, timeoutCtx, dec, sd.unaryInt)
		if err != nil {
			info.Code, info.Desc = uint32(status.Code(err)), status.Convert(err).Message()
			return &api.Empty{}, info, nil
		}
		if timeoutCtx.Err() != nil {
			info.Code, info.Desc = uint32(codes.DeadlineExceeded), timeoutCtx.Err().Error()
			return &api.Empty{}, info, nil
		}
		return reply, info, nil
	}
	info.Code, info.Desc = uint32(codes.Unimplemented), opts.FullMethodName
	return &api.Empty{}, info, nil
}
