package transport

import (
	"cmp"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
)

// CallOptions is the concrete CallOption: each non-zero field overrides its
// counterpart in the header, except FullMethodName and StreamID — the header
// keeps values it already carries and only takes the option's when its own is
// empty. RoundTrip's explicit method argument and the transport-allocated id
// therefore cannot be replaced by later options. Metadatas accumulates instead
// of overriding.
type CallOptions api.CallOptions

// apply merges c into opts field by field: a non-zero field in c replaces what
// an earlier option put there, and a zero one leaves it alone. FullMethodName
// and StreamID run the other way: opts keeps either value it already carries,
// so a method supplied directly to RoundTrip and a transport-allocated stream
// id remain authoritative. apply never fills in a default, so "this header
// named no timeout" survives to the call site: Invoke and RoundTrip fold the
// context deadline in, and desc.unary falls back to WithServerTimeout.
func (c *CallOptions) apply(opts *api.CallOptions) {
	opts.Timeout = cmp.Or(c.Timeout, opts.Timeout)
	opts.FullMethodName = cmp.Or(opts.FullMethodName, c.FullMethodName)
	opts.Service = cmp.Or(c.Service, opts.Service)
	opts.Code = cmp.Or(c.Code, opts.Code)
	opts.Desc = cmp.Or(c.Desc, opts.Desc)
	opts.Metadatas = append(opts.Metadatas, c.Metadatas...)
	opts.StreamID = cmp.Or(opts.StreamID, c.StreamID)
	opts.EncodingName = cmp.Or(c.EncodingName, opts.EncodingName)
}

// MergeCallOptions merges opts into dest in the order given, using the same
// rules (*CallOptions).apply follows for a single option: a non-zero field
// overrides what an earlier one put there, Metadatas accumulate, and
// FullMethodName and StreamID only fill empty slots. It substitutes no default,
// so the header still shows that a call named no timeout or encoding, and the
// call site folds in its own deadline.
func MergeCallOptions(dest *api.CallOptions, opts ...CallOption) {
	for _, o := range opts {
		o.apply(dest)
	}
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

// WithTimeout stores the server fallback for a request whose header names no
// timeout; desc.unary still caps that fallback at defaultTimeout. Current client
// unary calls use WithReadTimeout or the caller's earlier deadline, and
// createStream adds no timeout. Zero restores defaultTimeout.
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

// WithCodec registers c in the process-wide encoding registry when the option
// is applied. The registry key is c.Name() lowercased, and a same-name
// registration replaces the previous entry, including the built-in proto entry.
// The resulting V1 adapter is unpooled. A nil codec panics when Name is read.
func WithCodec(c encoding.Codec) Option {
	return func(t *Options) {
		t.RegisterCodec(c)
	}
}

// Options holds per-transport timeout and stream-limit configuration. Codec
// registration and lookup are delegated to the process-wide encoding registry.
type Options struct {
	maxStreams   uint32
	timeout      time.Duration
	readTimeout  time.Duration
	writeTimeout time.Duration
	keepalive    time.Duration
}

// Keepalive returns the period at which an idle connection is pinged. It is
// the fixed defaultKeepalive for every connection, not derived from a caller's
// timeout.
func (o *Options) Keepalive() time.Duration {
	return o.keepalive
}

// Timeout returns the fallback handler timeout stored by WithTimeout. The
// client does not apply this value to its RPCs.
func (o *Options) Timeout() time.Duration {
	return o.timeout
}

// RegisterCodec publishes c in the process-wide registry through its V1
// adapter. It has no per-Options state.
func (o *Options) RegisterCodec(c encoding.Codec) {
	encoding.RegisterCodecV1(c)
}

// GetCodec resolves contentSubtype in the process-wide registry. Unknown and
// empty names fall back to the built-in protobuf codec.
func (o *Options) GetCodec(contentSubtype string) encoding.CodecV2 {
	return encoding.GetCodec(contentSubtype)
}

// DefaultOptions returns independent transport defaults. Codec registration is
// process-wide and is not initialized here.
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
	encoding.CodecV2
}

// send writes m as two frames: the call options as the header, then m as the
// payload, in that order, so the peer stays on a frame boundary. The header goes
// through the entry named encoding.Name — the frame that announces the body's
// subtype cannot itself depend on that answer — and the body through the entry
// named by the merged options. Both frames are freed when send returns. The
// stream id travels inside opts; a zero id there leaves the frame unroutable.
//
// An empty or unknown subtype resolves to the built-in protobuf fallback.
// Callers normally fill the subtype first: RoundTrip and createStream use
// encoding.Name, while desc.Handle normalizes an empty request subtype before
// constructing its reply options.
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
	h, err := s.Marshal(&opt)
	if err != nil {
		return err
	}
	defer h.Free()
	codec := s.GetCodec(opt.EncodingName)
	b, err := codec.Marshal(m)
	if err != nil {
		return err
	}
	defer b.Free()
	return s.Sender.Send(h.ReadOnlyData(), b.ReadOnlyData())
}
