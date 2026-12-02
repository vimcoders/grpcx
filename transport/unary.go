package transport

import (
	"cmp"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// unary is the client-side state of one unary RPC: its odd stream id, bounded
// context, single receive slot and cleanup hooks, plus the Sender used by
// RoundTrip. The embedded Options remains zero because client resolves all
// codecs and call options before creating the call.
//
// unary implements AwakeCloser, not grpc.ClientStream. NewStream creates a
// clientStream instead. RoundTrip writes the request through Sender and waits in
// recv until Awake delivers the response header options and payload.
type unary struct {
	Options
	Sender
	id           uint32
	c            chan *reply
	ctx          context.Context
	cancel       context.CancelFunc
	deleteStream func(id uint32)
	sync.Once
}

// CloseSend deregisters the unary RPC exactly once, then closes it. No
// end-of-stream frame is sent: a unary request is already complete when its one
// payload goes out. The once covers deregistration, so a second CloseSend skips
// the delete while Close stays repeatable.
func (s *unary) CloseSend() error {
	// CloseSend always reports success, so the close error is only cleanup.
	defer func() { _ = s.Close() }()
	s.Once.Do(func() {
		if s.deleteStream != nil {
			s.deleteStream(s.id)
		}
		// TODO: send an end-of-stream frame once streaming lands and the header
		// grows a flag for it.
	})
	return nil
}

// Close cancels the stream context, waking any pending recv through its
// context branch. The cancel is idempotent, so a repeated Close is harmless.
// The receive slot is never closed and never read again: Handle checks the
// stream context before it parks a reply, so a torn-down call hands the payload
// back to the pool instead of leaving it in a slot no one will read.
func (s *unary) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	return nil
}

// Awake reads one response payload from recv and hands it to the caller waiting
// in recv through the single receive slot, tagged with the decoded header
// options. A successful handoff transfers buffer ownership to RoundTrip.
//
// ctx is accepted for dispatch symmetry and not used; s.ctx controls stream
// lifetime. If that context has ended or the slot is occupied, Awake frees the
// new payload, cancels the call and returns nil.
func (s *unary) Awake(ctx context.Context, recv Recver, opts ...CallOption) error {
	b, err := recv.Recv()
	if err != nil {
		return err
	}
	if s.ctx.Err() != nil {
		b.Free()
		return s.Close()
	}
	reply := &reply{CallOptions: opts, Buffer: b}
	select {
	case s.c <- reply:
		return nil
	default:
		b.Free()
		return s.Close()
	}
}

// recv waits for the reply slot or for the call to end.
//
// The code depends on why the context ended, not on the outcome: a canceled
// context reports Canceled, an expired deadline reports Unavailable. Two
// deadlines land on the deadline branch and are not told apart here — the
// caller's own and the transport's read timeout — because the stream context
// cannot say which one fired. Close cancels every live stream while it walks
// the table, which lands here as Canceled too.
//
// The slot is never closed today, so the !ok branch is a guard only: a recv
// parked here is woken by the context, never by the slot.
func (s *unary) recv() (*reply, error) {
	select {
	case <-s.ctx.Done():
		if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
			return nil, status.Unavailable.Err()
		}
		return nil, status.Canceled.Err()
	case response, ok := <-s.c:
		if !ok {
			return nil, status.Canceled.Err()
		}
		return response, nil
	}
}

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
// message. If the handler context has expired after the handler returns, the
// result is replaced by codes.DeadlineExceeded. Only payload read failures are
// returned directly to the dispatcher.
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
	// becomes InvalidArgument in the reply options; the payload is still freed by
	// the deferred call and the connection remains usable.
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
