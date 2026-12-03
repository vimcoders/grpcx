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
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"

	"github.com/vimcoders/grpcx/generated/api"

	"github.com/vimcoders/grpcx/encoding"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// client is the RoundTripper implementation: it owns the connection, the call
// table and the receive loop that demultiplexes responses. Invoke and RoundTrip
// resolve encoding.Name from the embedded registry, which DialContext appends
// the built-in entry to last through defaultCodec, so marshalled proto
// messages come from the frame pool unless a caller entry claims that name.
// Handle resolves reply headers through the same registry entry, so a caller
// codec registered under encoding.Name must also handle api.CallOptions.
//
// streams, unaryID and streamID are guarded by the embedded RWMutex. Unary RPCs
// allocate odd ids and client streams allocate even ids from independent
// sequences, while both kinds occupy the same table and maxStreams budget.
// deleteStream and getStream take the lock per frame, so the receive loop never
// holds it while a call is being handed its reply.
type client struct {
	Options
	RoundTripper
	SendCloser
	streams map[uint32]AwakeCloser
	// unaryID starts at 1 and streamID at 2; each advances by two after every
	// allocation, keeping unary and non-server-streaming RPC ids disjoint.
	streamID uint32
	unaryID  uint32
	sync.Once
	sync.RWMutex
}

// Dial connects to endpoint over TCP with the background context.
func Dial(endpoint string, opts ...Option) (RoundTripper, error) {
	return DialContext(context.Background(), endpoint, opts...)
}

// DialContext connects to endpoint over TCP, applies opts to both the
// transport configuration and the connection, then starts the receive loop.
// The dial itself runs under defaultTimeout, not WithTimeout: that option
// only reaches Ping, so a slow dial is bounded by the package default.
//
// opts are applied twice: once inside newChannel for the connection, and once
// here into a fresh Options so the client has its own registry. The built-in
// entry is appended through defaultCodec after every option has run, so it sits
// last in the registry: a caller entry registered under encoding.Name comes
// first and wins the lookup.
//
// The receive loop runs under context.WithoutCancel(ctx): the dialing context
// stops governing the connection once DialContext returns, and Close is what
// takes it down.
func DialContext(ctx context.Context, endpoint string, opts ...Option) (RoundTripper, error) {
	d := net.Dialer{
		Timeout: defaultTimeout,
	}
	cc, err := d.DialContext(ctx, "tcp", endpoint)
	if err != nil {
		return nil, err
	}
	ch := newChannel(cc, opts...)
	opt := DefaultOptions()
	for _, o := range opts {
		o(&opt)
	}
	codec := opt.defaultCodec()
	opt.registeredCodecs = append(opt.registeredCodecs, codec)
	rt := &client{
		SendCloser: ch,
		Options:    opt,
		streams:    make(map[uint32]AwakeCloser),
		unaryID:    1,
		streamID:   2,
	}
	go func() {
		if err := rt.Handle(context.WithoutCancel(ctx), ch); err != nil {
			slog.Debug("transport: receive loop exited", "endpoint", endpoint, "error", err)
		}
	}()
	return rt, nil
}

// Handle runs the receive loop: it reads and dispatches frames until the
// connection breaks or ctx is canceled, then closes the transport. DialContext
// starts it with a context that never ends, so the dialing context has no say
// over the connection's lifetime: Close is the only way down.
func (c *client) Handle(ctx context.Context, recv Recver) error {
	// The receive loop owns the connection; a close error here has nobody left
	// to report to, and the loop's own error is what it returns.
	//
	// Resolve the reply-header codec once from the registry. A caller entry
	// under encoding.Name overrides the built-in protobuf codec and must be able
	// to decode api.CallOptions as well as the bodies it handles elsewhere.
	codec, err := c.GetCodec(encoding.Name)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	for {
		select {
		case <-ctx.Done():
			return status.Canceled.Err()
		default:
			if err := c.interceptor(ctx, recv, codec); err != nil {
				return err
			}
		}
	}
}

// interceptor reads one response header, resolves its RPC by stream id and lets
// that RPC's Awake read the payload. For an unknown id it reads and frees the
// payload itself, keeping the connection aligned for the next header.
func (c *client) interceptor(ctx context.Context, recv Recver, codec Codec) error {
	opts, err := decodeCallOptions(recv, codec)
	if err != nil {
		return err
	}
	s := c.getStream(opts.StreamID)
	if s != nil {
		return s.Awake(ctx, recv, WithCallOptions(opts))
	}
	b, err := recv.Recv()
	if err != nil {
		return err
	}
	defer b.Free()
	return nil
}

// createUnary allocates the next unary id, registers the call in the table and
// derives a cancellable context for it.
//
// The id is unaryID itself, so calls take 1, 3, 5, … and unaryID steps by two
// after every allocation. Even ids belong to createStream's independent
// sequence. An id is only claimed when its slot is free, so a wrap past
// MaxUint32 that lands on a live RPC is refused instead of overwriting it.
//
// It fails with codes.ResourceExhausted once maxStreams is reached, and with
// codes.Unavailable after Close has zeroed the limit: zero is the closed
// marker.
//
// Call options are merged into the header after the allocated id and
// encoding.Name are set, so they can name the method, service, timeout, metadata
// and status fields without moving the call onto another stream or changing its
// body subtype. Invoke and RoundTrip pass the method that way. The call context
// is cut at readTimeout, or at the caller's deadline when that is nearer, so a
// caller deadline further out never widens the call. Options.timeout does not
// apply here.
func (c *client) createUnary(ctx context.Context, opts ...CallOption) (*clientStream, error) {
	c.Lock()
	defer c.Unlock()
	// maxStreams is never zero while the transport is open — WithMaxStreams
	// replaces zero with the default — so a zero limit can only come from
	// Close, and a call on a closed transport fails instead of allocating a
	// stream.
	if c.maxStreams == 0 {
		return nil, status.Unavailable.Err()
	}
	if len(c.streams) >= int(c.maxStreams) {
		return nil, status.ResourceExhausted.Err()
	}
	if _, ok := c.streams[c.unaryID]; ok {
		return nil, status.ResourceExhausted.Err()
	}
	timeout := c.readTimeout
	if dl, ok := ctx.Deadline(); ok {
		timeout = min(cmp.Or(time.Until(dl), timeout), timeout)
	}
	childCtx, cancel := context.WithTimeout(ctx, timeout)
	in := &api.CallOptions{
		StreamID:     c.unaryID,
		EncodingName: encoding.Name,
	}
	if dl, ok := ctx.Deadline(); ok {
		in.Timeout = time.Until(dl).Milliseconds()
	}
	if medatas, ok := metadata.GetMetadata(ctx); ok {
		for k, v := range medatas {
			in.Metadatas = append(in.Metadatas, k, v)
		}
	}
	MergeCallOptions(in, opts...)
	s := clientStream{
		cancel:       cancel,
		ctx:          childCtx,
		Options:      c.Options,
		deleteStream: c.deleteStream,
		c:            make(chan *reply, 1),
		Sender:       c.SendCloser,
		CallOption:   WithCallOptions(in),
	}
	c.streams[c.unaryID] = &s
	c.unaryID += 2
	return &s, nil
}

// createStream allocates the next even id and registers a clientStream. It
// shares maxStreams and the stream table with unary calls, returning
// ResourceExhausted when either budget is exhausted and Unavailable after Close.
//
// Unlike createUnary, it adds no read timeout: the child context only carries
// the caller's deadline and cancellation. The client's Options and Sender are
// copied into the embedded sender. The header starts with the allocated id and
// encoding.Name; the supplied options are merged after them, so they can set the
// method and status fields but cannot replace either. SendMsg then emits that
// header and a protobuf body on this stream.
func (c *client) createStream(ctx context.Context, opts ...CallOption) (*clientStream, error) {
	c.Lock()
	defer c.Unlock()
	// maxStreams is never zero while the transport is open — WithMaxStreams
	// replaces zero with the default — so a zero limit can only come from
	// Close, and a call on a closed transport fails instead of allocating a
	// stream.
	if c.maxStreams == 0 {
		return nil, status.Unavailable.Err()
	}
	if len(c.streams) >= int(c.maxStreams) {
		return nil, status.ResourceExhausted.Err()
	}
	if _, ok := c.streams[c.streamID]; ok {
		return nil, status.ResourceExhausted.Err()
	}
	childCtx, cancel := context.WithCancel(ctx)
	in := &api.CallOptions{
		StreamID:     c.streamID,
		EncodingName: encoding.Name,
	}
	if medatas, ok := metadata.GetMetadata(ctx); ok {
		for k, v := range medatas {
			in.Metadatas = append(in.Metadatas, k, v)
		}
	}
	MergeCallOptions(in, opts...)
	s := clientStream{
		cancel:       cancel,
		ctx:          childCtx,
		Options:      c.Options,
		deleteStream: c.deleteStream,
		c:            make(chan *reply, 1),
		Sender:       c.SendCloser,
		CallOption:   WithCallOptions(in),
	}
	c.streams[c.streamID] = &s
	c.streamID += 2
	return &s, nil
}

// NewStream creates a clientStream unless desc.ServerStreams is true, which is
// rejected with codes.Unimplemented. desc must be non-nil. The full method name
// is retained for SendMsg headers; grpc.CallOption values are accepted for
// interface compatibility and ignored. The returned stream implements Context,
// SendMsg, RecvMsg, CloseSend, Header and Trailer: Header reports the request
// metadata and Trailer the last reply's metadata.
func (c *client) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	if ok := desc.ServerStreams; ok {
		return nil, status.Unimplemented.Err()
	}
	in := CallOptions{FullMethodName: method}
	return c.createStream(ctx, &in)
}

// deleteStream removes the stream from the table so no further frame is
// routed to it.
func (c *client) deleteStream(id uint32) {
	c.Lock()
	defer c.Unlock()
	delete(c.streams, id)
}

// getStream looks up the stream by id, returning nil when it is already gone.
func (c *client) getStream(sid uint32) AwakeCloser {
	c.RLock()
	defer c.RUnlock()
	return c.streams[sid]
}

// Invoke performs one unary call: it encodes req through the codec registered
// under encoding.Name, hands the bytes to RoundTrip, then decodes the reply into
// reply with that same codec. The header, the stream id, the caller deadline and
// the status check all belong to RoundTrip. grpc.CallOption values are accepted
// for interface compatibility and ignored; metadata and the deadline travel
// through ctx.
//
// The request buffer is freed when Invoke returns, and the header buffer when
// RoundTrip returns. RoundTrip has written both frames to the connection before
// it returns, so on the success path the bytes are already on the wire; on an
// error the write either completed or closed the connection, so nothing is left
// pending on a pooled buffer.
func (c *client) Invoke(ctx context.Context, method string, req any, reply any, _ ...grpc.CallOption) error {
	codec, err := c.GetCodec(encoding.Name)
	if err != nil {
		return err
	}
	b, err := codec.Marshal(req)
	if err != nil {
		return err
	}
	defer b.Free()
	result, err := c.RoundTrip(ctx, b.ReadOnlyData(), &CallOptions{FullMethodName: method})
	if err != nil {
		return err
	}
	defer result.Free()
	if err := codec.Unmarshal(result, reply); err != nil {
		return err
	}
	return nil
}

// RoundTrip sends b as one payload frame on a fresh stream and returns the
// reply payload as a Buffer the caller owns and frees. b goes on the wire as
// given, which lets a relay forward bytes it cannot interpret.
//
// The header is built in createUnary: the stream id and encoding.Name this
// transport allocated, the caller's context deadline folded into Timeout,
// context metadata appended to Metadatas, and finally opts merged over those
// fields. StreamID remains the one field opts cannot replace: the allocated id
// stays, because a frame aimed at another stream has no entry in this
// transport's table and the call would fail. A reply whose code is not OK is
// freed here and comes back as a status error with that code and description.
//
// The header is encoded through the codec registered under encoding.Name and
// freed on return; by then Send has written it, and a failure to write has
// closed the connection rather than leaving the frames queued.
//
// A registry with no entry under encoding.Name is reported before the call is
// allocated, so a transport that never registered its built-in codec fails the
// call instead of writing a header nothing can decode.
func (c *client) RoundTrip(ctx context.Context, b []byte, opts ...CallOption) (Buffer, error) {
	codec, err := c.GetCodec(encoding.Name)
	if err != nil {
		return nil, err
	}
	s, err := c.createUnary(ctx, opts...)
	if err != nil {
		return nil, err
	}
	// The half-close is best effort: a failure to send it is already covered by
	// whatever error the call returns.
	defer func() { _ = s.CloseSend() }()
	// The header names encoding.Name unless a caller option overrides it:
	// RoundTrip is the path Ping takes, and it passes no CallOption at all, so
	// the default has to come from here for the peer to resolve the body codec
	// under the same name.
	in := api.CallOptions{}
	s.apply(&in)
	h, err := codec.Marshal(&in)
	if err != nil {
		return nil, err
	}
	defer h.Free()
	if err := s.Sender.Send(h.ReadOnlyData(), b); err != nil {
		return nil, err
	}
	reply, err := s.recv()
	if err != nil {
		return nil, err
	}
	var out api.CallOptions
	reply.apply(&out)
	// A failed call carries no payload the caller wants — the peer answers with
	// api.Empty — so the buffer goes back to the pool here and the caller only
	// gets the status error.
	if code := codes.Code(out.Code); code != codes.OK {
		reply.Free()
		return nil, status.Error(code, out.Desc)
	}
	// The reply buffer is the caller's from here on. Free hands it to the pool
	// unless it is too small to keep: the pool drops a buffer below its 1KB
	// pooling threshold.
	return reply.Buffer, nil
}

// Ping keeps the connection active by running a RoundTrip with a nil payload,
// so the request body is a zero-length frame. The header names no method, so
// the server can only answer codes.Unimplemented; that answer counts as proof
// the connection is alive, and every other error is propagated.
//
// A reply whose code is not OK has already been freed by RoundTrip. A peer that
// answers a methodless ping with codes.OK returns a payload to Ping, and the
// deferred Free below returns that buffer to its owner even though Ping has no
// use for its bytes. The built-in dispatcher answers codes.Unimplemented, so the
// successful-payload path is only for peers with different ping semantics.
//
// The balancer relies on Ping, so an idle connection never reaches the read
// deadline.
//
// Its budget is min(Timeout(), Keepalive()), not the stream's read timeout: a
// health check has to fail before the next one is due. Under the defaults that
// is defaultTimeout, a third of the keepalive period.
func (c *client) Ping(ctx context.Context) error {
	childCtx, cancel := context.WithTimeout(ctx, min(c.Timeout(), c.Keepalive()))
	defer cancel()
	b, err := c.RoundTrip(childCtx, nil)
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			return nil
		}
		return err
	}
	defer b.Free()
	return nil
}

// Close tears the transport down once: it cancels every live call, empties
// the call table, then closes the connection, so a second call is a no-op.
//
// A call in flight is woken by its own cancel and reports codes.Canceled —
// codes.Unavailable when its deadline fired first. It cannot tell whether the
// peer ran the handler, so it does not report a result.
//
// The limit is then zeroed as the closed marker: WithMaxStreams never stores
// zero, so zero can only mean closed, and createUnary refuses every later call
// with codes.Unavailable. The close error is dropped: the connection is already
// being thrown away.
func (c *client) Close() error {
	c.Once.Do(func() {
		defer c.SendCloser.Close()
		c.Lock()
		defer c.Unlock()
		for _, s := range c.streams {
			_ = s.Close()
		}
		clear(c.streams)
		// Zero is the closed marker, not a "no cap" request: createUnary compares
		// against it, and WithMaxStreams can never produce it.
		c.maxStreams = 0
	})
	return nil
}
