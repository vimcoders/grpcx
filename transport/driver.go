package transport

import (
	"context"
	"io"
	"math"
	"net"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"google.golang.org/grpc"
)

const (
	// messageHeaderLength is the fixed frame header: a 4-byte payload length.
	// The stream id travels inside the protobuf header frame, not the frame
	// header.
	messageHeaderLength = 4
	// messageLengthMax caps a single frame payload, aligned with the standard
	// gRPC default.
	messageLengthMax = 4 * 1024 * 1024
	// readBufSize is the per-connection read-ahead; the channel sizes its
	// bufio.Reader to min(messageLengthMax, readBufSize). A quarter of
	// messageLengthMax is enough: the reader only has to cover the 4-byte frame
	// header and payloads that arrive in bursts. A payload at least this large
	// is read directly once the buffer drains. messageLengthMax itself cost
	// 4MB of heap per connection.
	readBufSize = 32 * 1024
	// defaultMaxStreams is the default maximum number of concurrent streams
	// per connection.
	defaultMaxStreams = math.MaxUint16
	// defaultTimeout is the default per-request timeout stored in Options, the
	// value defaultWriteTimeout derives from, and the starting point of a ping's
	// budget. Unary calls do not run under it: they are cut at
	// defaultReadTimeout, and the server caps a unary handler at defaultTimeout
	// after the header/WithServerTimeout fallback. createStream adds no timeout
	// of its own. Ping caps its budget at defaultKeepalive.
	defaultTimeout = time.Second
	// defaultReadTimeout bounds how long the reader waits for the next frame
	// before treating the connection as dead. It must stay well above the
	// keepalive period, or idle connections are torn down between pings.
	defaultReadTimeout = 3 * defaultKeepalive
	// defaultWriteTimeout bounds a single write: Send arms the write deadline on
	// every call and writes every frame of it before returning.
	defaultWriteTimeout = defaultTimeout
	// defaultKeepalive is the idle period at which the round robin balancer pings
	// a connection. It is three defaultTimeouts rather than gRPC's ten-second
	// client keepalive floor: grpcx carries the ping itself, so no peer applies
	// that policy, and a ping has to fail before the next one is due. The read
	// timeout is three of these intervals, so an idle connection gets two pings
	// before the reader gives up on it.
	defaultKeepalive = 3 * defaultTimeout
)

// RoundTripper is the client-side transport: it dispatches unary RPCs, creates
// supported client streams and keeps the connection alive. Implementations are
// safe for concurrent use by multiple goroutines.
type RoundTripper interface {
	// RoundTrip sends p as one payload frame on a fresh stream and returns the
	// reply payload as a Buffer the caller owns and frees. The bytes go on the
	// wire as given: p is a message body the caller already has, not an object
	// to encode.
	//
	// The frames are written before RoundTrip returns, so the caller may reuse
	// p as soon as RoundTrip has returned, whichever way the call ended.
	RoundTrip(context.Context, []byte, ...CallOption) (Buffer, error)
	// Ping sends an empty request to keep the connection from hitting the read
	// deadline.
	Ping(context.Context) error
	grpc.ClientConnInterface
	io.Closer
}

// Sender writes frames onto one connection: every argument becomes a single
// length-prefixed frame, so a caller sends the header and the payload as two
// frames. The slices are borrowed, not owned: a failed write can leave them
// half-sent, so the caller keeps them until Send returns, and Send never stores
// them for a later write.
type Sender interface {
	Send(...[]byte) error
}

// Recver reads one frame at a time with the length header already stripped.
// The buffer is owned by the caller, and its Free returns it to the pool; a
// zero-length frame comes back as an empty Buffer rather than nil.
type Recver interface {
	Recv() (Buffer, error)
}

// SendCloser is a Sender that also closes the connection. Frames a Send was
// still writing when the close landed are lost rather than retried.
type SendCloser interface {
	Sender
	io.Closer
}

// RecvCloser is a Recver that also closes the connection.
type RecvCloser interface {
	Recver
	io.Closer
}

// Handler serves one accepted connection. Handle is called once per accepted
// connection, owns every frame read from and written to it, and returns when
// the connection breaks or ctx is canceled; returning an error closes the
// connection. ServerOptions implements it, which is what a Server embeds to
// expose the per-connection entry point.
type Handler interface {
	Handle(ctx context.Context, c net.Conn) error
}

// Channel is one connection seen as both ends of the framing: a handler reads
// the request frame with Recv and writes the reply frame with Send on the same
// connection, so the two are passed together.
type Channel interface {
	Sender
	Recver
}

// ServiceRegistrar is the registration half of the gRPC server interface.
// ServerOptions implements it, so a Server can embed it and keep
// RegisterService a promoted method without owning a field for it.
type ServiceRegistrar = grpc.ServiceRegistrar

// Buffer is one frame payload and the right to free it: ReadOnlyData is the
// bytes as they arrived, Free returns the storage to the pool.
//
// Free is not idempotent — the value carries no reference count — so a Buffer
// has exactly one owner at a time and is freed exactly once. RoundTrip hands
// the reply over to the caller under that rule; the server side frees a
// buffer as soon as the handler is done with it.
type Buffer interface {
	Free()
	ReadOnlyData() []byte
}

// Codec turns one message into a Buffer and back.
//
// Marshal returns a buffer the caller owns and frees: it can come from the
// frame pool, in which case Free returns it, or from an encoding that allocates
// its own bytes, in which case Free is a no-op. Unmarshal only reads the
// buffer; ownership stays with the caller. Name is the content-subtype the codec
// advertises on the wire, and it is the key the registry resolves a header
// against.
//
// Two wrappers exist. defaultCodec is the built-in entry and handles
// proto.Message with protobuf in both directions, using a pool buffer when
// marshalling, and holds nothing else: a value that is not a proto.Message is
// refused with Unimplemented there. emptyCodec delegates every value, proto
// included, and hands out buffers the pool never owns. Every codec a caller
// registers through WithCodec or WithServerCodec is wrapped in emptyCodec, so a
// custom encoding never reaches the pool.
type Codec interface {
	Name() string
	Marshal(any) (Buffer, error)
	Unmarshal(Buffer, any) error
}

// reply is one response frame as it comes off the wire: the call options that
// carry the status and the payload buffer, kept together because the caller
// needs both at the same point. CallOptions holds the options the dispatcher
// passed in, which RoundTrip folds into the reply header to read the code out.
// Buffer is embedded so Free and ReadOnlyData reach whoever takes the frame out
// of the receive slot.
type reply struct {
	CallOption
	Buffer
}

// CallOption mutates the outgoing request header before it is marshalled.
type CallOption interface {
	apply(*api.CallOptions)
}

// AwakeCloser is the receive-side dispatch target for one RPC. The connection
// decodes a header first, then Awake reads that RPC's payload from recv and
// delivers it to the waiting caller. Close cancels the RPC and wakes its receive
// path. Keeping payload reads inside Awake lets unary and streaming targets
// apply their own delivery and buffer-ownership rules.
type AwakeCloser interface {
	Awake(context.Context, Recver, CallOption) error
	io.Closer
}
