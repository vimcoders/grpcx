package transport

import (
	"cmp"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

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
	var opts api.CallOptions
	if err := codec.Unmarshal(p, &opts); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &opts, nil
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
// Ping reads it, capping its budget at Keepalive(). A unary call ends at
// WithReadTimeout or the caller's earlier deadline; createStream derives a
// cancellable context without adding either timeout. The server uses this value
// as the fallback for a header that names no timeout, then caps the handler at
// defaultTimeout. The header timeout comes from the caller's context deadline.
// Zero falls back to defaultTimeout.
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
// and the bytes never come from the frame pool. The built-in entry is the
// separate one DialContext and DefaultServerOptions append through
// defaultCodec under encoding.Name, and it is always the pooled defaultCodec.
// Registering under encoding.Name does not add to it: GetCodec returns the
// first match, and every option runs before the built-in entry is appended, so
// a caller's entry under that name is the one a call resolves — and one that
// cannot handle proto.Message fails every call that asks for the built-in
// format.
func WithCodec(c encoding.Codec) Option {
	return func(t *Options) {
		t.RegisterCodec(c)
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
// encoding.Name, always as a pointer so the registry holds one shape
// everywhere. It is a method rather than a package value so every dialed
// transport and every server owns an entry of its own, and it returns no error
// because there is nothing to resolve: the built-in format is protobuf.
func (o *Options) defaultCodec() Codec {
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
	return nil, status.Error(codes.Unimplemented, contentSubtype)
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
// Unimplemented. Callers normally fill the subtype first: RoundTrip and
// createStream use encoding.Name, while defaultUnaryHandler normalizes an empty
// request subtype before constructing its reply options.
//
// m must be a value the body codec accepts. Nil is not one: the built-in entry
// answers Unimplemented for it, again with nothing written.
//
// Freeing on return is safe because Send has written every frame before it
// returns: a pooled header or body goes back to the pool only after its bytes
// are on the connection.
func (s sender) send(m any, opts ...CallOption) error {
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
