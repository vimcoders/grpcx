package transport

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// upperCodec is a stub encoding.Codec whose name carries upper case, so a test
// can tell a lookup by the registered key from a lookup by the name as given. The
// counters are atomic because a server may consult the codec on its own goroutine.
type upperCodec struct {
	marshalled []any
	unmarshals atomic.Int64
}

// Name implements encoding.Codec.
func (c *upperCodec) Name() string { return "TEST-Upper" }

// Marshal implements encoding.Codec.
func (c *upperCodec) Marshal(v any) ([]byte, error) {
	c.marshalled = append(c.marshalled, v)
	return []byte("stub"), nil
}

// Unmarshal implements encoding.Codec.
func (c *upperCodec) Unmarshal(_ []byte, _ any) error {
	c.unmarshals.Add(1)
	return nil
}

// failingCodec refuses every value, so a test can drive the error branches of
// the wrappers.
type failingCodec struct{}

// Name implements encoding.Codec.
func (failingCodec) Name() string { return "TEST-Failing" }

// Marshal implements encoding.Codec.
func (failingCodec) Marshal(any) ([]byte, error) { return nil, status.Internal.Err() }

// Unmarshal implements encoding.Codec.
func (failingCodec) Unmarshal([]byte, any) error { return status.Internal.Err() }

// protoNamedCodec is a stub encoding.Codec that registers under encoding.Name, so
// a test can tell which entry a call resolves when both claim the same subtype.
// The counter is atomic because the server consults it on its own goroutine.
type protoNamedCodec struct{ called atomic.Int64 }

// Name implements encoding.Codec.
func (c *protoNamedCodec) Name() string { return encoding.Name }

// Marshal implements encoding.Codec.
func (c *protoNamedCodec) Marshal(any) ([]byte, error) {
	c.called.Add(1)
	return []byte("stub"), nil
}

// Unmarshal implements encoding.Codec and counts calls from either side.
func (c *protoNamedCodec) Unmarshal([]byte, any) error {
	c.called.Add(1)
	return nil
}

// headerCountingCodec delegates real protobuf work while counting CallOptions
// marshals and unmarshals. One codec can be shared by client and server because
// its counters are atomic.
type headerCountingCodec struct {
	encoding.Codec
	marshals   atomic.Int64
	unmarshals atomic.Int64
}

// Marshal implements encoding.Codec.
func (c *headerCountingCodec) Marshal(v any) ([]byte, error) {
	if _, ok := v.(*api.CallOptions); ok {
		c.marshals.Add(1)
	}
	return c.Codec.Marshal(v)
}

// Unmarshal implements encoding.Codec.
func (c *headerCountingCodec) Unmarshal(p []byte, v any) error {
	if _, ok := v.(*api.CallOptions); ok {
		c.unmarshals.Add(1)
	}
	return c.Codec.Unmarshal(p, v)
}

// namedCodec is a transport Codec with a name of its own, which is what the
// process-wide registry takes.
type namedCodec struct{ name string }

// Name implements Codec.
func (c *namedCodec) Name() string { return c.name }

// Marshal implements Codec.
func (c *namedCodec) Marshal(any) (Buffer, error) { return emptyBuffer([]byte("stub")), nil }

// Unmarshal implements Codec.
func (c *namedCodec) Unmarshal(Buffer, any) error { return nil }

// TestDefaultCodecName covers the registry key: the built-in entry advertises
// the content-subtype every request header carries.
func TestDefaultCodecName(t *testing.T) {
	if got := (&defaultCodec{}).Name(); got != encoding.Name {
		t.Errorf("Name = %q, want %q", got, encoding.Name)
	}
}

// TestDefaultCodecRoundTripsAProtoMessage covers both directions: Marshal hands
// out a buffer holding the wire bytes, and Unmarshal reads another message out
// of it.
func TestDefaultCodecRoundTripsAProtoMessage(t *testing.T) {
	codec := &defaultCodec{}
	in := &api.EchoRequest{Message: "hi"}

	b, err := codec.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	want, err := proto.Marshal(in)
	if err != nil {
		t.Fatalf("reference marshal: %v", err)
	}
	if got := b.ReadOnlyData(); string(got) != string(want) {
		t.Errorf("bytes = %x, want %x", got, want)
	}

	var out api.EchoRequest
	if err := codec.Unmarshal(b, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Message != "hi" {
		t.Errorf("message = %q, want hi", out.Message)
	}
	b.Free()
}

// TestDefaultCodecRefusesAValueItCannotEncode covers the guard: anything that is
// not a proto.Message is refused in both directions rather than encoded some
// other way.
func TestDefaultCodecRefusesAValueItCannotEncode(t *testing.T) {
	codec := &defaultCodec{}

	if _, err := codec.Marshal("text"); err == nil {
		t.Error("Marshal accepted a string")
	} else if c := status.Code(err); c != codes.Unimplemented {
		t.Errorf("Marshal error code = %v, want Unimplemented", c)
	}

	b := defaultBuffer([]byte("text"))
	if err := codec.Unmarshal(b, new(string)); err == nil {
		t.Error("Unmarshal accepted a *string")
	} else if c := status.Code(err); c != codes.Unimplemented {
		t.Errorf("Unmarshal error code = %v, want Unimplemented", c)
	}
}

// TestDefaultCodecMarshalIsAFreshBuffer covers the pool discipline: two marshals
// of the same message hand out two buffers, so freeing one never disturbs the
// other.
func TestDefaultCodecMarshalIsAFreshBuffer(t *testing.T) {
	codec := &defaultCodec{}
	in := &api.EchoRequest{Message: "hi"}

	b1, err := codec.Marshal(in)
	if err != nil {
		t.Fatalf("first Marshal: %v", err)
	}
	b2, err := codec.Marshal(in)
	if err != nil {
		t.Fatalf("second Marshal: %v", err)
	}
	first := string(append([]byte(nil), b1.ReadOnlyData()...))
	b1.Free()
	if got := string(b2.ReadOnlyData()); got != first {
		t.Errorf("second buffer = %q after the first was freed, want %q", got, first)
	}
	b2.Free()
}

// TestEmptyBufferFreeDoesNothing covers the wrapper around bytes the pool never
// owned: Free is a no-op, and the bytes stay readable.
func TestEmptyBufferFreeDoesNothing(t *testing.T) {
	b := emptyBuffer([]byte("bytes"))
	b.Free()
	if got := string(b.ReadOnlyData()); got != "bytes" {
		t.Errorf("bytes after Free = %q, want bytes", got)
	}
}

// TestEmptyCodecDelegatesEveryValue covers the wrapper a registered codec goes
// through: proto included, every value reaches the embedded codec, and the result
// is a buffer Free cannot hand back to the pool.
func TestEmptyCodecDelegatesEveryValue(t *testing.T) {
	inner := &upperCodec{}
	codec := &emptyCodec{inner}

	if got := codec.Name(); got != "TEST-Upper" {
		t.Errorf("Name = %q, want TEST-Upper", got)
	}
	if _, err := codec.Marshal(&api.EchoRequest{Message: "hi"}); err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if len(inner.marshalled) != 1 {
		t.Errorf("embedded Marshal calls = %d, want 1", len(inner.marshalled))
	}
	b, err := codec.Marshal("anything")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, ok := b.(emptyBuffer); !ok {
		t.Errorf("buffer is %T, want emptyBuffer", b)
	}
	b.Free()

	var out api.EchoResponse
	if err := codec.Unmarshal(emptyBuffer([]byte("stub")), &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if inner.unmarshals.Load() != 1 {
		t.Errorf("embedded Unmarshal calls = %d, want 1", inner.unmarshals.Load())
	}
}

// TestEmptyCodecReportsTheEmbeddedError covers the failure path: an encoding that
// refuses a value keeps its error, and the buffer it returns is still a non-nil
// interface over emptyBuffer.
func TestEmptyCodecReportsTheEmbeddedError(t *testing.T) {
	codec := &emptyCodec{failingCodec{}}
	b, err := codec.Marshal("anything")
	if err == nil {
		t.Fatal("Marshal succeeded through a failing codec")
	}
	if !errors.Is(err, status.Internal.Err()) {
		t.Errorf("Marshal error = %v, want the embedded status", err)
	}
	if b == nil {
		t.Fatal("Marshal returned a nil Buffer")
	}
	if len(b.ReadOnlyData()) != 0 {
		t.Errorf("failed Marshal returned %d bytes, want none", len(b.ReadOnlyData()))
	}
	if err := codec.Unmarshal(emptyBuffer(nil), "anything"); !errors.Is(err, status.Internal.Err()) {
		t.Errorf("Unmarshal error = %v, want the embedded status", err)
	}
}

// TestRegisterCodecKeysByNameLowercased covers the process-wide registry: the key
// is the lowercased name, and a lookup has to use that spelling.
func TestRegisterCodecKeysByNameLowercased(t *testing.T) {
	codec := &namedCodec{name: "TEST-Upper"}
	RegisterCodec(codec)

	if got := GetCodec("test-upper"); got != Codec(codec) {
		t.Errorf("GetCodec(lowercased) = %v, want the registered codec", got)
	}
	if got := GetCodec("TEST-Upper"); got != nil {
		t.Errorf("GetCodec(as registered) = %v, want nil", got)
	}
}

// TestRegisterCodecReplacesUnderTheSameName covers the overwrite: a later
// registration under the same lowercased key wins, and the earlier one is gone.
func TestRegisterCodecReplacesUnderTheSameName(t *testing.T) {
	first := &namedCodec{name: "TEST-Upper"}
	second := &namedCodec{name: "TEST-Upper"}
	RegisterCodec(first)
	RegisterCodec(second)

	if got := GetCodec("test-upper"); got != Codec(second) {
		t.Errorf("GetCodec = %v, want the later registration", got)
	}
}

// TestGetCodecReportsAMiss covers the miss: an unknown subtype resolves to nil
// instead of a substitute.
func TestGetCodecReportsAMiss(t *testing.T) {
	if got := GetCodec("TEST-Unknown"); got != nil {
		t.Errorf("GetCodec(unknown) = %v, want nil", got)
	}
}
