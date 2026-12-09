package encoding

import (
	"github.com/vimcoders/grpcx/mem"
	"google.golang.org/grpc/encoding"
)

// Name is the name of the codec.
const Name = "proto"

// Codec is an alias for encoding.Codec.
type Codec = encoding.Codec

// CodecV2 is the buffer-based codec contract. Marshal transfers ownership of
// the returned buffer to the caller; Unmarshal borrows its input and never frees
// it. Name identifies the content-subtype used for registration and lookup.
type CodecV2 interface {
	Name() string
	Marshal(any) (mem.Buffer, error)
	Unmarshal(mem.Buffer, any) error
}
