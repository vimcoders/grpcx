package mem

import "google.golang.org/grpc/mem"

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

// BufferPool is gRPC's buffer-pool contract, re-exported for custom codecs.
type BufferPool = mem.BufferPool
