/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// reply is one response frame as it comes off the wire: the call options that
// carry the status and the payload buffer, kept together because the caller
// needs both at the same point. CallOptions holds the options the dispatcher
// passed in, which RoundTrip folds into the reply header to read the code out.
// Buffer is embedded so Free and ReadOnlyData reach whoever takes the frame out
// of the receive slot.
type reply struct {
	CallOptions []CallOption
	Buffer
}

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
	ctx          context.Context
	id           uint32
	c            chan *reply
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
func (s *unary) Handle(ctx context.Context, b Buffer, opts ...CallOption) error {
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

// CallOption mutates the outgoing request header before it is marshalled.
type CallOption interface {
	apply(*api.CallOptions)
}

// CallOptions is the concrete CallOption: each non-zero field overrides its
// counterpart in the header, except StreamID — the header keeps the id it
// already carries and only takes the option's when its own is zero, so a caller
// cannot move a frame onto another stream. Metadatas accumulates instead of
// overriding.
type CallOptions api.CallOptions

// apply merges c into opts field by field: a non-zero field in c replaces what
// an earlier option put there, and a zero one leaves it alone. StreamID runs
// the other way: opts keeps the id it already carries and c only fills it while
// opts has none, so a header the transport built keeps its own stream. apply
// never fills in a default, so "this header named no timeout" survives to the
// call site: Invoke and RoundTrip fold the context deadline in, and
// defaultUnaryHandler.Handle falls back to WithServerTimeout.
func (c *CallOptions) apply(opts *api.CallOptions) {
	opts.Timeout = cmp.Or(c.Timeout, opts.Timeout)
	opts.FullMethodName = cmp.Or(c.FullMethodName, opts.FullMethodName)
	opts.Service = cmp.Or(c.Service, opts.Service)
	opts.Code = cmp.Or(c.Code, opts.Code)
	opts.Desc = cmp.Or(c.Desc, opts.Desc)
	opts.Metadatas = append(opts.Metadatas, c.Metadatas...)
	opts.StreamID = cmp.Or(opts.StreamID, c.StreamID)
	opts.EncodingName = cmp.Or(c.EncodingName, opts.EncodingName)
}

// MergeCallOptions merges opts into dest in the order given, using the same
// rules (*CallOptions).apply follows for a single option: a non-zero field
// overrides what an earlier one put there, Metadatas accumulate, and StreamID
// only fills an empty slot. It substitutes no default, so the header still
// shows that a call named no timeout or encoding, and the call site folds in
// its own deadline.
func MergeCallOptions(dest *api.CallOptions, opts ...CallOption) {
	for _, o := range opts {
		o.apply(dest)
	}
}

// decodeCallOptions reads the request header frame off recv and returns the
// header the wire actually carried. The caller supplies the header codec: both
// client and server resolve it from their registries under encoding.Name, so it
// is the built-in protobuf codec only when no caller entry claims that name. The
// subtype named by the decoded header applies to the body, not to this lookup.
// Callers use the result for dispatch and hand it to WithCallOptions when the
// handler should see the same metadata and deadline.
func decodeCallOptions(recv Recver, codec Codec) (*api.CallOptions, error) {
	p, err := recv.Recv()
	if err != nil {
		return nil, err
	}
	defer p.Free()
	var header api.CallOptions
	if err := codec.Unmarshal(p, &header); err != nil {
		return nil, err
	}
	return &header, nil
}

// WithCallOptions turns an already decoded request header into a CallOption,
// so the handler sees the call it was dispatched from without re-parsing the
// frame. Every field is copied, EncodingName included: it is the content-subtype
// the peer named, and a reply that does not repeat it would be encoded in a
// format the peer never asked for.
func WithCallOptions(readonly *api.CallOptions) CallOption {
	return &CallOptions{
		FullMethodName: readonly.FullMethodName,
		Service:        readonly.Service,
		Timeout:        readonly.Timeout,
		Metadatas:      readonly.Metadatas,
		Code:           readonly.Code,
		Desc:           readonly.Desc,
		StreamID:       readonly.StreamID,
		EncodingName:   readonly.EncodingName,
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
func (d *defaultUnaryHandler) Handle(ctx context.Context, b Buffer, opts ...CallOption) (reply any, err error) {
	// The reply header carries the request's stream id and content-subtype: the id
	// puts the answer on the stream that asked, and the subtype lets the peer decode
	// the body with the entry it chose. Code and Desc are left for a status this
	// request does not name yet: zero is codes.OK.
	defer func() {
		if r := recover(); r != nil {
			reply, err = nil, status.Error(codes.Internal, fmt.Sprintf("recover: %v", r))
		}
	}()
	var opt api.CallOptions
	for _, v := range opts {
		v.apply(&opt)
	}
	metadatas, err := metadata.ParsePairs(opt.Metadatas...)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	timeout := min(cmp.Or(time.Duration(opt.Timeout)*time.Millisecond, d.timeout, defaultTimeout), defaultTimeout)
	timeoutCtx, cancel := context.WithTimeout(metadata.WithMetadata(ctx, metadatas), timeout)
	defer cancel()
	// The lookup is exact: a header that names no content-subtype resolves to
	// nothing here and the call is refused with Unimplemented. Only the reply
	// side normalizes an empty subtype to encoding.Name, so a request has to
	// name an entry this registry holds.
	codec, err := d.GetCodec(opt.EncodingName)
	if err != nil {
		return nil, status.Error(codes.Unimplemented, err.Error())
	}
	dec := func(in any) error { return codec.Unmarshal(b, in) }
	res, err := d.Handler(d.imp, timeoutCtx, dec, d.unaryInt)
	if err != nil {
		return nil, err
	}
	if timeoutCtx.Err() != nil {
		return nil, status.Error(codes.DeadlineExceeded, timeoutCtx.Err().Error())
	}
	return res, nil
}

// sender writes one message onto the connection as a pair of frames: the
// marshalled call options as the header, the marshalled message as the payload.
// The client uses it to send a request, the server to send a reply, which is
// why it carries neither verb in its shape.
type sender struct {
	Options
	Sender
}

// send writes m as two frames: the call options as the header, then m as the
// payload, in that order, so the peer stays on a frame boundary. The header goes
// through the entry named encoding.Name — the frame that announces the body's
// subtype cannot itself depend on that answer — and the body through the entry
// named by the merged options. Both frames are freed when send returns. The
// stream id travels inside opts; a zero id there leaves the frame unroutable.
//
// A header that names a subtype this registry does not hold fails with
// Unimplemented, and so does a header that names none: the lookup is exact, and
// only the reply side substitutes encoding.Name for an empty subtype.
//
// m must be a value the body codec accepts. Nil is not one: the built-in entry
// answers Unimplemented for it, again with nothing written.
//
// Freeing on return is safe because Send has written every frame before it
// returns: a pooled header or body goes back to the pool only after its bytes
// are on the connection.
func (s *sender) send(m any, opts ...CallOption) error {
	opt := api.CallOptions{}
	for _, v := range opts {
		v.apply(&opt)
	}
	hcodec, err := s.GetCodec(encoding.Name)
	if err != nil {
		return err
	}
	codec, err := s.GetCodec(opt.EncodingName)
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
	return s.Sender.Send(h.ReadOnlyData(), b.ReadOnlyData())
}
