// Package mem pools the buffers a frame payload is read into.
//
// GetBuf returns a slice whose length is the requested size, drawn from gRPC's
// process-wide buffer pool; Free returns it. Buffer couples the bytes with that
// Free, so a payload travels as one value: ReadOnlyData is what arrived, and
// Free is the single owner handing the storage back.
//
// Free is not idempotent and the value carries no reference count, so a Buffer
// has exactly one owner and is freed exactly once. A buffer that never came from
// the pool frees nothing.
package mem
