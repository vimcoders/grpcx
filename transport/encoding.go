package transport

import (
	"strings"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/protobuf/proto"
)

// emptyBuffer is a Buffer over bytes the frame pool never owned. Free does
// nothing, so any encoding.Codec result can be handed out as a Buffer.
type emptyBuffer []byte

// Free does nothing: these bytes did not come from getmbuf.
func (e emptyBuffer) Free() {
}

// ReadOnlyData returns the underlying bytes as they are.
func (e emptyBuffer) ReadOnlyData() []byte {
	return e
}

// defaultCodec is the built-in Codec installed by DefaultOptions under
// encoding.Name. It handles proto.Message only: messages are marshalled into a
// pool buffer and decoded with proto.Unmarshal. Other values are refused with
// Unimplemented; custom encodings are registered separately and unpooled.
type defaultCodec struct {
}

// Name implements Codec. The name is the built-in content-subtype, which is the
// key the registry holds this entry under.
func (c *defaultCodec) Name() string {
	return encoding.Name
}

// Marshal implements Codec. For a proto.Message it sizes the buffer with
// proto.Size and calls MarshalAppend with UseCachedSize; the returned slice is
// discarded and the pooled buffer is returned with its original length. Every
// other type is refused with Unimplemented.
func (c defaultCodec) Marshal(v any) (Buffer, error) {
	if vv, ok := v.(proto.Message); ok {
		n := proto.Size(vv)
		p := getmbuf(n)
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
func (c defaultCodec) Unmarshal(b Buffer, v any) error {
	if vv, ok := v.(proto.Message); ok {
		return proto.Unmarshal(b.ReadOnlyData(), vv)
	}
	return status.Unimplemented.Err()
}

// emptyCodec adapts any encoding.Codec to Codec without special-casing proto.
// Every value, proto.Message included, goes through the embedded codec, and the
// result is always an emptyBuffer. It is what RegisterCodec wraps around every
// codec a caller registers, so bytes a custom encoding produces never reach the
// frame pool and Free on them is a no-op.
type emptyCodec struct {
	encoding.Codec
}

// Name implements Codec: it is the embedded codec's name, which is the
// content-subtype this entry is looked up by.
func (c emptyCodec) Name() string {
	return c.Codec.Name()
}

// Marshal implements Codec by handing the value to the embedded codec.
func (c emptyCodec) Marshal(v any) (Buffer, error) {
	return c.marshal(v)
}

// marshal calls the embedded codec and returns its bytes as an emptyBuffer, so
// they are never handed back to the frame pool. On error the bytes are nil but the
// result is still a non-nil interface, because the concrete type emptyBuffer is
// what makes it non-nil.
func (c emptyCodec) marshal(v any) (emptyBuffer, error) {
	return c.Codec.Marshal(v)
}

// Unmarshal implements Codec: it hands the buffer's bytes to the embedded codec
// and leaves the buffer's ownership with the caller.
func (c emptyCodec) Unmarshal(b Buffer, v any) error {
	return c.Codec.Unmarshal(b.ReadOnlyData(), v)
}

// registeredCodecs is the process-wide registry. Nothing in the transport reads
// it: a client and a server resolve codecs through Options.GetCodec, which owns
// its own slice. It exists for callers that want to publish a codec once for the
// whole process.
var registeredCodecs = make(map[string]Codec)

// RegisterCodec publishes codec in the process-wide registry, keyed by its
// lowercased Name(). A later registration under the same name replaces the
// earlier one.
//
// The map is written without synchronization, so registrations have to happen
// before any goroutine can call GetCodec: register at initialization, not while
// calls are in flight. A nil codec panics here, because the key comes from
// Name().
func RegisterCodec(codec Codec) {
	contentSubtype := strings.ToLower(codec.Name())
	registeredCodecs[contentSubtype] = codec
}

// GetCodec gets a registered Codec by content-subtype, or nil if no Codec is
// registered for the content-subtype. The lookup is exact: the map holds
// lowercased keys, so the content-subtype is expected to be lowercase.
func GetCodec(contentSubtype string) Codec {
	if c, ok := registeredCodecs[contentSubtype]; ok {
		return c
	}
	return dftCodec
}

var dftCodec = &defaultCodec{}

// Marshal encodes msg through the built-in codec: protobuf for a proto.Message,
// Unimplemented for anything else. The transport does not route the call header
// through it — the header is marshalled by the client and server Codecs — so this
// stays the entry point for a caller that wants that encoding explicitly.
func Marshal(v any) (Buffer, error) {
	codec := GetCodec(encoding.Name)
	return codec.Marshal(v)
}

// Unmarshal decodes p into msg with the built-in codec. It is a standalone
// helper for callers that explicitly want protobuf decoding. Transport client
// headers instead use the registry codec passed to decodeCallOptions; server
// request headers always use transport's built-in defaultCodec.
func Unmarshal(b Buffer, v any) error {
	codec := GetCodec(encoding.Name)
	return codec.Unmarshal(b, v)
}
