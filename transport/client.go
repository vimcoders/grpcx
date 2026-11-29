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

// Option configures the transport Options.
type Option func(*Options)

// WithMaxStreams caps how many concurrent streams a connection may carry.
// Zero falls back to defaultMaxStreams.
func WithMaxStreams(n uint32) Option {
	return func(t *Options) {
		t.maxStreams = cmp.Or(n, uint32(defaultMaxStreams))
	}
}

// WithTimeout sets Options.timeout, the value Options.Timeout reports. Only
// Ping reads it, capping its budget at Keepalive(); a client stream ends at
// WithReadTimeout or the caller's deadline, and the server clamps a handler at
// WithServerTimeout. The header timeout comes from the caller's context
// deadline. Zero falls back to defaultTimeout.
func WithTimeout(d time.Duration) Option {
	return func(t *Options) {
		t.timeout = cmp.Or(d, defaultTimeout)
	}
}

// WithReadTimeout sets how long a channel waits for the next frame before
// giving up on the connection. Both sides use it: ServerOptions.Handle passes
// it to every accepted connection's channel, and the client's own channel
// reads replies under it. Zero falls back to defaultReadTimeout.
func WithReadTimeout(d time.Duration) Option {
	return func(so *Options) {
		so.readTimeout = cmp.Or(d, defaultReadTimeout)
	}
}

// WithWriteTimeout sets how long a write may take before failing the call.
// Both sides use it: ServerOptions.Handle passes it to every accepted
// connection's channel, and the client's own channel writes requests under
// it. Zero falls back to defaultWriteTimeout.
func WithWriteTimeout(d time.Duration) Option {
	return func(so *Options) {
		so.writeTimeout = cmp.Or(d, defaultWriteTimeout)
	}
}

// WithCodec registers c as another entry in the options' codec registry, keyed
// by c.Name(), and stores it exactly as given, nil included: there is no nil
// check, and a nil c panics the moment a value reaches it through the nil
// interface.
//
// A registered entry is always unpooled: RegisterCodec wraps it in an
// emptyCodec, so every value it encodes, proto.Message included, is handed to c
// and the bytes never come from the frame pool. The batching threshold does not
// change that; it only decides the shape of the built-in entry
// defaultCodec appends, which is what DialContext and
// DefaultServerOptions register under encoding.Name.
func WithCodec(c encoding.Codec) Option {
	return func(t *Options) {
		t.RegisterCodec(c)
	}
}

// WithBufSize sets the batching threshold in bytes, capped at
// defaultMaxBufSize. The value is stored as given: n <= 0 writes a non-positive
// threshold, and Send only queues a batch while the pending byte count is below
// it, which no byte count ever is. Zero is the package default and therefore
// also turns batching off.
//
// With batching on, Send queues the caller's slices by reference until the
// flush, so a payload given to RoundTrip must neither change nor be freed
// between Send returning nil and that flush. With batching off, the bytes are
// already written when Send returns. The flush interval is not configurable;
// the timer runs at defaultFlushInterval.
func WithBufSize(n int) Option {
	return func(c *Options) {
		c.bufsize = min(n, defaultMaxBufSize)
	}
}

// Options holds the transport configuration shared by the client and the
// server sides. registeredCodecs is the registry a call resolves its codec
// from: WithCodec appends the entries a caller asks for, and DialContext and
// DefaultServerOptions append the built-in one through defaultCodec.
// GetCodec looks an entry up by content-subtype.
type Options struct {
	maxStreams       uint32
	timeout          time.Duration
	readTimeout      time.Duration
	writeTimeout     time.Duration
	keepalive        time.Duration
	bufsize          int
	registeredCodecs []Codec
}

// Keepalive returns the period at which an idle connection is pinged. It is
// the fixed defaultKeepalive for every connection, not derived from a caller's
// timeout.
func (o *Options) Keepalive() time.Duration {
	return o.keepalive
}

// Timeout returns the per-request timeout set by WithTimeout. Only Ping reads
// it, and it caps the value at Keepalive().
func (o *Options) Timeout() time.Duration {
	return o.timeout
}

// defaultCodec builds the built-in entry the transport registers under
// encoding.Name, always as a pointer so the registry holds one shape whatever
// the threshold. With batching on it returns an emptyCodec, which keeps every
// value off the frame pool so a frame queued in the pending batch cannot be
// handed back before the flush has written it. With batching off it returns a
// defaultCodec, which marshals proto messages into pooled buffers.
func (o *Options) defaultCodec() Codec {
	if o.bufsize > 0 {
		return &emptyCodec{encoding.GetCodec(encoding.Name)}
	}
	return &defaultCodec{}
}

// RegisterCodec appends codec to the registry, wrapped so every value it
// encodes stays off the frame pool. The entry is keyed by codec.Name(), which
// is what a request header carries as its content-subtype; entries registered
// under the same name are not deduplicated, and GetCodec returns the first
// match.
func (o *Options) RegisterCodec(codec encoding.Codec) {
	o.registeredCodecs = append(o.registeredCodecs, &emptyCodec{codec})
}

// GetCodec resolves contentSubtype to the first registered entry that advertises
// it, compared as given: a lookup is case-sensitive even though the process-wide
// registry lowercases names on insert. A miss reports Unimplemented rather than
// substituting another codec, so a header naming a subtype this side does not
// have fails instead of silently decoding with the wrong wire format.
func (o *Options) GetCodec(contentSubtype string) (Codec, error) {
	for _, v := range o.registeredCodecs {
		if v.Name() == contentSubtype {
			return v, nil
		}
	}
	return nil, status.Unimplemented.Err()
}

// DefaultOptions returns the transport configuration with every field set to
// its package default.
func DefaultOptions() Options {
	opt := Options{
		timeout:      defaultTimeout,
		maxStreams:   defaultMaxStreams,
		readTimeout:  defaultReadTimeout,
		writeTimeout: defaultWriteTimeout,
		keepalive:    defaultKeepalive,
	}
	return opt
}

// client is the RoundTripper implementation: it owns the connection, the
// stream table and the receive loop that demultiplexes responses. Invoke and
// RoundTrip resolve encoding.Name from the embedded registry, which DialContext
// appends the built-in entry to last through defaultCodec, so the batching
// threshold decides whether proto messages take a pooled buffer. The receive
// loop is the one exception: Handle decodes every reply header with a fresh
// built-in defaultCodec instead of consulting the registry, because a header is
// always protobuf whatever subtype the body names.
type client struct {
	Options
	RoundTripper
	SendCloser
	streams  map[uint32]*clientStream
	streamID uint32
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
// entry is appended last through defaultCodec, after every option has
// run, so the batching threshold is already final when its shape is chosen: with
// batching on it is an emptyCodec, and a frame queued in the pending batch is
// never handed back to the pool before the flush has written it.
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
		streams:    make(map[uint32]*clientStream),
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
	// The header codec is the built-in one rather than a registry lookup: a
	// reply header is always protobuf, whatever subtype its body announces.
	codec := &defaultCodec{}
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

// interceptor reads one response frame, resolves the stream by its id and hands
// the header and payload to it. A frame whose stream is already gone is
// discarded so the next frame stays on a boundary.
func (c *client) interceptor(ctx context.Context, recv Recver, codec Codec) error {
	opts, err := decodeCallOptions(recv, codec)
	if err != nil {
		return err
	}
	b, err := recv.Recv()
	if err != nil {
		return err
	}
	s := c.getStream(opts.StreamID)
	if s == nil {
		b.Free()
		return nil
	}
	return s.Handle(ctx, b, WithCallOptions(opts))
}

// createStream allocates the next stream id, registers it in the stream table
// and derives a cancellable context for it.
//
// It fails with codes.ResourceExhausted once maxStreams is reached, and with
// codes.Unavailable after Close has zeroed the limit: zero is the closed
// marker. An id is only claimed when the slot is free, so a wrap past MaxUint32
// that lands on a live stream is refused instead of overwriting it.
//
// Call options are ignored: Invoke and RoundTrip build and marshal the header
// themselves. The stream context is cut at readTimeout, or at the caller's
// deadline when that is nearer, so a caller deadline further out never widens
// the stream. Options.timeout does not apply here.
func (c *client) createStream(ctx context.Context, _ ...CallOption) (*clientStream, error) {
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
	streamID := c.streamID + 1
	if _, ok := c.streams[streamID]; ok {
		return nil, status.ResourceExhausted.Err()
	}
	timeout := c.readTimeout
	if dl, ok := ctx.Deadline(); ok {
		timeout = min(cmp.Or(time.Until(dl), timeout), timeout)
	}
	childCtx, cancel := context.WithTimeout(ctx, timeout)
	s := clientStream{
		ctx:          childCtx,
		id:           streamID,
		Sender:       c.SendCloser,
		cancel:       cancel,
		deleteStream: c.deleteStream,
		c:            make(chan *reply, 1),
	}
	c.streams[s.id] = &s
	c.streamID = streamID
	return &s, nil
}

// NewStream is not implemented: grpcx carries unary calls only, so every stream
// request is rejected with codes.Unimplemented. The method exists to satisfy
// grpc.ClientConnInterface; desc, method and opts are ignored.
func (c *client) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Unimplemented.Err()
}

// deleteStream removes the stream from the table so no further frame is
// routed to it.
func (c *client) deleteStream(id uint32) {
	c.Lock()
	defer c.Unlock()
	delete(c.streams, id)
}

// getStream looks up the stream by id, returning nil when it is already gone.
func (c *client) getStream(sid uint32) *clientStream {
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
// RoundTrip returns. On the success path RoundTrip has already received the
// reply, so both frames are on the wire. On an error, or under batching, a
// frame can still be pending when its buffer goes back to the pool.
func (c *client) Invoke(ctx context.Context, method string, req any, reply any, _ ...grpc.CallOption) error {
	codec, err := c.Options.GetCodec(encoding.Name)
	if err != nil {
		return err
	}
	b, err := codec.Marshal(req)
	if err != nil {
		return err
	}
	defer b.Free()
	response, err := c.RoundTrip(ctx, b.ReadOnlyData(), &CallOptions{
		FullMethodName: method,
		EncodingName:   encoding.Name,
	})
	if err != nil {
		return err
	}
	defer response.Free()
	if err := codec.Unmarshal(response, reply); err != nil {
		return err
	}
	return nil
}

// RoundTrip sends b as one payload frame on a fresh stream and returns the
// reply payload as a Buffer the caller owns and frees. b goes on the wire as
// given, which lets a relay forward bytes it cannot interpret.
//
// The header is built here: the stream id this transport allocated, then opts,
// then the caller's context deadline folded into Timeout, then context metadata
// appended to Metadatas. StreamID is the one field opts cannot replace: the
// allocated id stays, because a frame aimed at another stream has no entry in
// this transport's table and the call would fail. A reply whose code is not OK
// is freed here and comes back as a status error with that code and description.
//
// The header is encoded through the codec registered under encoding.Name and
// freed on return. With batching off the write has already completed by then; with
// batching on the header and the payload can both still sit in the pending batch.
//
// A registry with no entry under encoding.Name is reported before the stream is
// allocated, so a transport that never registered its built-in codec fails the
// call instead of writing a header nothing can decode.
func (c *client) RoundTrip(ctx context.Context, b []byte, opts ...CallOption) (Buffer, error) {
	codec, err := c.GetCodec(encoding.Name)
	if err != nil {
		return nil, err
	}
	s, err := c.createStream(ctx)
	if err != nil {
		return nil, err
	}
	// The half-close is best effort: a failure to send it is already covered by
	// whatever error the call returns.
	defer func() { _ = s.CloseSend() }()
	// The header names the built-in subtype unless a caller option overrides it:
	// RoundTrip is the path Ping takes, and it passes no CallOption at all, so
	// the default has to come from here for the header to be decodable by the
	// peer's built-in entry.
	in := api.CallOptions{StreamID: s.id, EncodingName: encoding.Name}
	for _, o := range opts {
		o.apply(&in)
	}
	if dl, ok := ctx.Deadline(); ok {
		in.Timeout = time.Until(dl).Milliseconds()
	}
	if medatas, ok := metadata.GetMetadata(ctx); ok {
		for k, v := range medatas {
			in.Metadatas = append(in.Metadatas, k, v)
		}
	}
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
	for _, v := range reply.CallOptions {
		v.apply(&out)
	}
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
// A reply whose code is not OK has already been freed by RoundTrip, so the
// common path frees every frame it touched. The buffer a peer returns with
// codes.OK is dropped here without being freed: the ping has no use for a
// payload, and the frame is left to the collector instead of going back to the
// pool. That only happens when a peer answers a methodless ping successfully,
// which the built-in dispatcher never does.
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

// Close tears the transport down once: it cancels every live stream, empties
// the stream table, then closes the connection, so a second call is a no-op.
//
// A call in flight is woken by the stream's cancel and reports codes.Canceled —
// codes.Unavailable when its own deadline fired first. It cannot tell whether
// the peer ran the handler, so it does not report a result.
//
// The limit is then zeroed as the closed marker: WithMaxStreams never stores
// zero, so zero can only mean closed, and createStream refuses every later
// call with codes.Unavailable. The close error is dropped: the connection is
// already being thrown away.
func (c *client) Close() error {
	c.Once.Do(func() {
		defer c.SendCloser.Close()
		c.Lock()
		defer c.Unlock()
		for _, s := range c.streams {
			_ = s.Close()
		}
		clear(c.streams)
		// Zero is the closed marker, not a "no cap" request: createStream compares
		// against it, and WithMaxStreams can never produce it.
		c.maxStreams = 0
	})
	return nil
}
