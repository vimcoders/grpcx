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

// unary is the client-side state of one call: the stream id the frame carries,
// the context that bounds it, the receive slot and the cleanup hooks, plus the
// Sender the request goes out through.
//
// The embedded Options is left zero: createUnary never copies the client's
// options into it, and nothing in the transport reads an option off a unary —
// every per-call value is resolved by client before the call is created — so
// the embed only rounds out the method set.
//
// It implements none of grpc.ClientStream: NewStream rejects every stream
// request, so nothing is typed against this type, and there is no embedded
// interface to fall through to. Callers get a reply only through the receive
// slot: client.RoundTrip writes the request through the embedded Sender, then
// parks in recv until Handle hands the frame over.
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

// CloseSend deregisters the stream exactly once, then closes it. No end-of-
// stream frame is sent: grpcx carries unary calls only, so there is no stream
// to terminate. The once covers deregistration, so a second CloseSend skips the
// delete while Close stays repeatable.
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

// Handle receives the response payload the connection already read and hands it
// to the caller waiting in recv through the receive slot, tagged with the call
// options the dispatcher decoded from the header frame.
//
// The ctx parameter is accepted for the Handler shape and not used: the stream's
// own context is what decides whether the call still wants a reply, and that is
// the one this method reads.
//
// A call that has already ended — the stream context is done — drops the
// payload back to the pool, and so does an occupied slot: neither would ever
// be read.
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

// Handle decodes the request payload, applies the call metadata and the
// deadline, and returns the handler's reply to the dispatcher, which writes it
// back as a header frame and a payload frame. The payload buffer belongs to the
// caller: Handle reads it through dec and never frees it.
//
// The deadline is the first non-zero of the header timeout, WithServerTimeout
// and defaultTimeout, capped at defaultTimeout: a header that names a timeout
// wins over the option, and the option can only tighten the ceiling. The codec
// for this call is resolved from the header's content-subtype, so a request
// naming a subtype the server does not have fails before the payload is decoded;
// the returned status is Unimplemented and retains the registry lookup error.
// A handler that ran past its context is not allowed to claim success: the call
// reports DeadlineExceeded instead of the reply it produced.
//
// Malformed metadata is answered with codes.InvalidArgument; a handler error is
// returned as itself and turned into the response header's status code by the
// dispatcher; a panic is recovered with codes.Internal.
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
	// The lookup is exact: a header that names no content-subtype resolves to
	// nothing here and the call is refused with Unimplemented. Only the reply
	// side normalizes an empty subtype to encoding.Name, so a request has to
	// name an entry this registry holds.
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
