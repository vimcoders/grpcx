package transport

import (
	"cmp"
	"context"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// defaultUnaryHandler is the server-side view of one unary request: the codec
// registry and the timeout ceiling it inherits by embedding Options, the service
// implementation, the method handler resolved from the descriptor, and the
// interceptor to run. The channel's other settings stay on the channel, not on a
// single call; the codec for this call comes from the registry and the request
// header's content-subtype.
//
// A unary request is a single payload already off the wire, so the handler is
// called through grpc.MethodHandler with a decode function instead of a
// grpc.ServerStream. The stream id is not a field: it arrives with the call
// options the dispatcher hands in, and is copied into the reply header, so the
// reply lands on the stream the request came from.
type defaultUnaryHandler struct {
	Options
	imp      any
	unaryInt grpc.UnaryServerInterceptor
	Handler  grpc.MethodHandler
}

// Handle reads and frees one request payload, applies metadata and the deadline,
// and returns the reply plus the response-header options for interceptor to
// send. The payload buffer is always freed before Handle returns.
//
// The deadline is the first non-zero of the header timeout, WithServerTimeout
// and defaultTimeout, capped at defaultTimeout. The body codec is selected by
// the normalized content-subtype. Malformed metadata and an unknown subtype both
// produce an api.Empty reply with codes.InvalidArgument in the returned options;
// neither is returned as a Go error.
//
// A handler error likewise becomes an Empty reply carrying its status code and
// message; an error that carries no status, such as a body that failed to
// decode, maps to codes.Unknown. If the handler context has expired after the
// handler returns, the result is replaced by codes.DeadlineExceeded. Only payload
// read failures are returned directly to the dispatcher.
func (d defaultUnaryHandler) Handle(ctx context.Context, recv Recver, opts *api.CallOptions) (any, CallOption, error) {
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
	timeout := min(cmp.Or(time.Duration(opts.Timeout)*time.Millisecond, d.timeout, defaultTimeout), defaultTimeout)
	timeoutCtx, cancel := context.WithTimeout(metadata.WithMetadata(ctx, metadatas), timeout)
	defer cancel()
	// encodingName already replaces an empty subtype with encoding.Name. A miss
	// becomes InvalidArgument in the reply options and the payload is freed. The
	// dispatcher still cannot send that reply with the same unknown subtype.
	codec, err := d.GetCodec(encodingName)
	if err != nil {
		info.Code, info.Desc = uint32(codes.InvalidArgument), err.Error()
		return &api.Empty{}, info, nil
	}
	dec := func(in any) error { return codec.Unmarshal(b, in) }
	reply, err := d.Handler(d.imp, timeoutCtx, dec, d.unaryInt)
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

// defaultEmptyHandler answers every request whose method the descriptor does not
// declare. It consumes the payload so the connection stays on a frame boundary
// and returns an Empty body with Unimplemented, carrying the requested method in
// Desc and the request stream id back to the caller.
type defaultEmptyHandler struct {
}

func (d defaultEmptyHandler) Handle(ctx context.Context, recv Recver, opts *api.CallOptions) (any, CallOption, error) {
	b, err := recv.Recv()
	if err != nil {
		return nil, nil, err
	}
	defer b.Free()
	encodingName := cmp.Or(opts.EncodingName, encoding.Name)
	info := &CallOptions{
		StreamID:       opts.StreamID,
		EncodingName:   encodingName,
		Desc:           opts.FullMethodName,
		FullMethodName: opts.FullMethodName,
		Code:           uint32(codes.Unimplemented),
	}
	return &api.Empty{}, info, nil
}

// defaultHealthHandler implements the transport's built-in health endpoint.
type defaultHealthHandler struct {
	api.HealthServiceServer
}

// Ping returns an empty successful response without invoking application code.
func (d *defaultHealthHandler) Ping(ctx context.Context, in *api.PingRequest) (*api.PingResponse, error) {
	return &api.PingResponse{}, nil
}
