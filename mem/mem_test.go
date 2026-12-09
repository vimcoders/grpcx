package mem

import (
	"strconv"
	"testing"

	grpcmem "google.golang.org/grpc/mem"
)

func TestDefaultBufferPoolMatchesGRPCPool(t *testing.T) {
	if got, want := defaultBufferPool(), grpcmem.DefaultBufferPool(); got != want {
		t.Errorf("defaultBufferPool = %p, want gRPC default %p", got, want)
	}
}

func TestGetBufUsesRequestedLength(t *testing.T) {
	for _, size := range []int{0, 1, 31, 1024, 1025, 32 * 1024, 1024 * 1024} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			b := GetBuf(size)
			if got := len(b.ReadOnlyData()); got != size {
				t.Errorf("length = %d, want %d", got, size)
			}
			if got := cap(b.ReadOnlyData()); got < size {
				t.Errorf("capacity = %d, want at least %d", got, size)
			}
			if size > 0 {
				for i := range b.ReadOnlyData() {
					b.ReadOnlyData()[i] = byte(i)
				}
				if got := b.ReadOnlyData()[size-1]; got != byte(size-1) {
					t.Errorf("last byte = %d, want %d", got, byte(size-1))
				}
			}
			b.Free()
		})
	}
}
