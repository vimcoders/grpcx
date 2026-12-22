package transport

import (
	"context"
	"io"
	"math"
	"net"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/mem"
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
	// readBufSize caps the channel's per-connection read-ahead buffer at 32 KiB.
	// Larger payloads are read directly after the buffered prefix is drained;
	// allocating messageLengthMax here would instead reserve 4 MiB per connection.
	readBufSize = 32 * 1024
	// defaultMaxStreams is the default maximum number of concurrent streams
	// per connection.
	defaultMaxStreams = math.MaxUint16
	// defaultTimeout is the default value stored in Options and the basis of
	// defaultWriteTimeout. Client unary calls instead use defaultReadTimeout or
	// the caller's earlier deadline, and createStream adds no timeout. The server
	// caps each handler at defaultTimeout after applying the header timeout or
	// WithServerTimeout fallback.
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

// ClientConnInterface is the client-side connection: it dispatches unary RPCs,
// creates supported client streams, and embeds grpc.ClientConnInterface so an
// interceptor can forward a call straight to it. Health checks use Invoke
// through the generated HealthService client. Implementations are safe for
// concurrent use.
type ClientConnInterface interface {
	// RoundTrip sends method in the request header and p as one payload frame on
	// a fresh stream. The explicit method is authoritative: later CallOptions
	// cannot replace it. The reply Buffer is owned and freed by the caller, while
	// p's bytes go on the wire unchanged for relays that do not interpret them.
	//
	// The frames are written before RoundTrip returns, so the caller may reuse
	// p as soon as RoundTrip has returned, whichever way the call ended.
	RoundTrip(context.Context, string, []byte, ...CallOption) (mem.Buffer, error)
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
	Recv() (mem.Buffer, error)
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

// reply couples one response payload with its decoded CallOption. The option
// carries status, subtype and metadata; Buffer is embedded so ownership and
// read-only access travel together through the receive slot.
type reply struct {
	CallOption
	mem.Buffer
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
