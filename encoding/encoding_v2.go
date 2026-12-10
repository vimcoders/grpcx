package encoding

import (
	"strings"

	"github.com/vimcoders/grpcx/mem"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/protobuf/proto"
)

// registeredCodecs is the process-wide registry shared by every client and
// server. Transport Options forward lookups here instead of keeping per-instance
// codec lists.
var registeredCodecs = make(map[string]CodecV2)

// RegisterCodecV2 publishes c in the process-wide registry, keyed by its
// lowercased Name(). A later registration under the same name replaces the
// earlier one.
//
// The map is written without synchronization, so registrations have to happen
// before any goroutine can call GetCodec: register at initialization, not while
// calls are in flight. A nil codec panics here, because the key comes from
// Name().
func RegisterCodecV2(c CodecV2) {
	contentSubtype := strings.ToLower(c.Name())
	registeredCodecs[contentSubtype] = c
}

// RegisterCodecV1 adapts a byte-slice codec to CodecV2 and publishes it under
// its lowercased Name(). A later registration under the same name replaces the
// earlier one. Like RegisterCodecV2, it must run during initialization: registry
// writes are not synchronized with concurrent lookups. A nil codec panics while
// its name is read.
func RegisterCodecV1(c Codec) {
	contentSubtype := strings.ToLower(c.Name())
	registeredCodecs[contentSubtype] = &stdCodecV1{Codec: c}
}

// GetCodec looks up the exact content-subtype key. Registration lowercases
// names, but lookup does not normalize its argument. A missing key returns the
// built-in protobuf codec rather than nil, so callers always receive a codec.
func GetCodec(contentSubtype string) CodecV2 {
	if c, ok := registeredCodecs[contentSubtype]; ok {
		return c
	}
	return defaultCodecV2
}

var defaultCodecV2 = &stdCodecV2{}

type stdCodecV2 struct{}

// Name implements Codec. The name is the built-in content-subtype, which is the
// key the registry holds this entry under.
func (c stdCodecV2) Name() string {
	return Name
}

// Marshal implements Codec. For a proto.Message it sizes the buffer with
// proto.Size and calls MarshalAppend with UseCachedSize; the returned slice is
// discarded and the pooled buffer is returned with its original length. Every
// other type is refused with Unimplemented.
func (c stdCodecV2) Marshal(v any) (mem.Buffer, error) {
	if vv, ok := v.(proto.Message); ok {
		n := proto.Size(vv)
		p := mem.GetBuf(n)
		marshalOptions := proto.MarshalOptions{UseCachedSize: true}
		if _, err := marshalOptions.MarshalAppend(p[:0], vv); err != nil {
			p.Free()
			return nil, err
		}
		return p, nil
	}
	return nil, status.Unimplemented.Err()
}

// Unmarshal implements Codec symmetrically with Marshal: a proto.Message is
// decoded by protobuf, and every other value is refused with Unimplemented. The
// buffer is read, never freed.
func (c stdCodecV2) Unmarshal(b mem.Buffer, v any) error {
	if vv, ok := v.(proto.Message); ok {
		return proto.Unmarshal(b.ReadOnlyData(), vv)
	}
	return status.Unimplemented.Err()
}

// emptyBuffer is a Buffer over bytes the frame pool never owned. Free does
// nothing, so any encoding.Codec result can be handed out as a Buffer.
type emptyBuffer []byte

// Free does nothing: these bytes did not come from the buffer pool.
func (e emptyBuffer) Free() {
}

// ReadOnlyData returns the underlying bytes as they are.
func (e emptyBuffer) ReadOnlyData() []byte {
	return e
}

func newEmptyBuffer(b []byte) emptyBuffer {
	return b
}

// stdCodecV1 adapts a byte-slice Codec to CodecV2 without special-casing proto.
// Every value goes through the embedded codec and its result is wrapped in an
// emptyBuffer, so custom bytes never enter the frame pool and Free is a no-op.
type stdCodecV1 struct {
	Codec
}

// Name implements Codec: it is the embedded codec's name, which is the
// content-subtype this entry is looked up by.
func (c stdCodecV1) Name() string {
	return c.Codec.Name()
}

// Marshal implements Codec by handing the value to the embedded codec.
func (c stdCodecV1) Marshal(v any) (mem.Buffer, error) {
	b, err := c.Codec.Marshal(v)
	if err != nil {
		return nil, err
	}
	return newEmptyBuffer(b), nil
}

// Unmarshal implements Codec: it hands the buffer's bytes to the embedded codec
// and leaves the buffer's ownership with the caller.
func (c stdCodecV1) Unmarshal(b mem.Buffer, v any) error {
	return c.Codec.Unmarshal(b.ReadOnlyData(), v)
}

// Marshal serializes v with the codec currently registered under Name. The
// lookup happens on every call, so replacing the proto registration affects the
// next call; an absent registration uses the built-in protobuf codec. The caller
// owns the returned buffer and must free it exactly once.
func Marshal(v any) (mem.Buffer, error) {
	codec := GetCodec(Name)
	return codec.Marshal(v)
}

// Unmarshal decodes b with the codec currently registered under Name. The lookup
// happens on every call, with the built-in protobuf codec as the fallback. The
// input is borrowed and remains owned by the caller, which must free it when done.
func Unmarshal(b mem.Buffer, v any) error {
	codec := GetCodec(Name)
	return codec.Unmarshal(b, v)
}
