package mem

import "google.golang.org/grpc/mem"

// defaultBufferPool returns gRPC's process-wide default buffer pool.
func defaultBufferPool() mem.BufferPool {
	return mem.DefaultBufferPool()
}

// defaultBuffer is a frame payload backed by the buffers pool. Free returns it
// to the pool and must be called exactly once; it is a value type, so the
// returned Buffer interface holds a copy of the slice header, not a pointer.
type defaultBuffer []byte

// Free returns the storage to the pool.
func (e defaultBuffer) Free() {
	putmbuf(e)
}

// ReadOnlyData returns the bytes as they are.
func (e defaultBuffer) ReadOnlyData() []byte {
	return e
}

// buffers is the process-wide pool every frame payload is taken from, so a
// payload is recycled instead of allocated per call. The pool tops out at its
// largest size class; a frame above that is allocated fresh.
var buffers = defaultBufferPool()

// GetBuf returns a buffer whose length is exactly size and whose capacity is at
// least size. The pool may provide a larger size class, sliced back to size;
// requests that miss the pool allocate fresh storage.
func GetBuf(size int) defaultBuffer {
	// we can't use the standard New method on pool because we want to allocate
	// based on size.
	return *buffers.Get(size)
}

// putmbuf returns a buffer obtained from GetBuf to the pool.
func putmbuf(p []byte) {
	buffers.Put(&p)
}
