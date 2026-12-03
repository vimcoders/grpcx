package transport

import (
	"errors"
	"testing"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

// stubEncodingCodec is an encoding.Codec a test can steer: the transport only
// sees that interface when it wraps a caller codec.
type stubEncodingCodec struct {
	name      string
	marshal   func(any) ([]byte, error)
	unmarshal func([]byte, any) error
}

// Name returns the configured subtype.
func (c stubEncodingCodec) Name() string { return c.name }

// Marshal runs the configured hook.
func (c stubEncodingCodec) Marshal(v any) ([]byte, error) {
	if c.marshal == nil {
		return nil, nil
	}
	return c.marshal(v)
}

// Unmarshal runs the configured hook.
func (c stubEncodingCodec) Unmarshal(b []byte, v any) error {
	if c.unmarshal == nil {
		return nil
	}
	return c.unmarshal(b, v)
}

// TestDefaultCodecRoundTripsAProtoMessage covers the built-in codec in both
// directions: pooled bytes out, the same message back.
func TestDefaultCodecRoundTripsAProtoMessage(t *testing.T) {
	c := defaultCodec{}
	if got := c.Name(); got != encoding.Name {
		t.Errorf("Name = %q, want %q", got, encoding.Name)
	}

	in := &api.EchoRequest{Message: "encode me"}
	buf, err := c.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	defer buf.Free()

	var out api.EchoRequest
	if err := c.Unmarshal(buf, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Message != in.Message {
		t.Errorf("decoded %q, want %q", out.Message, in.Message)
	}
}

// TestDefaultCodecRefusesNonProtoValues covers the single-format promise: both
// directions refuse a value that is not a proto.Message.
func TestDefaultCodecRefusesNonProtoValues(t *testing.T) {
	c := defaultCodec{}
	if _, err := c.Marshal("not a message"); status.Code(err) != codes.Unimplemented {
		t.Errorf("Marshal code = %v, want Unimplemented", status.Code(err))
	}
	if err := c.Unmarshal(&trackedBuffer{}, "not a message"); status.Code(err) != codes.Unimplemented {
		t.Errorf("Unmarshal code = %v, want Unimplemented", status.Code(err))
	}
}

// TestEmptyBufferFreeIsANoop covers the buffer wrapper for bytes the pool never
// owned.
func TestEmptyBufferFreeIsANoop(t *testing.T) {
	b := emptyBuffer([]byte("bytes"))
	if got := string(b.ReadOnlyData()); got != "bytes" {
		t.Errorf("ReadOnlyData = %q, want bytes", got)
	}
	b.Free()
	if got := string(b.ReadOnlyData()); got != "bytes" {
		t.Errorf("Free mutated the bytes: %q", got)
	}
}

// TestEmptyCodecDelegatesEveryValue covers the wrapper around a caller codec:
// proto messages are not special-cased, and the bytes it returns never come from
// the pool.
func TestEmptyCodecDelegatesEveryValue(t *testing.T) {
	var sawMarshal any
	stub := stubEncodingCodec{
		name: "stub",
		marshal: func(v any) ([]byte, error) {
			sawMarshal = v
			return []byte("encoded"), nil
		},
		unmarshal: func(b []byte, v any) error {
			*(v.(*string)) = string(b)
			return nil
		},
	}
	c := emptyCodec{Codec: stub}

	if got := c.Name(); got != "stub" {
		t.Errorf("Name = %q, want stub", got)
	}
	buf, err := c.Marshal(&api.EchoRequest{Message: "x"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, ok := buf.(emptyBuffer); !ok {
		t.Errorf("Marshal returned %T, want emptyBuffer", buf)
	}
	if _, ok := sawMarshal.(*api.EchoRequest); !ok {
		t.Errorf("Marshal saw %T, want the proto message unchanged", sawMarshal)
	}

	var out string
	if err := c.Unmarshal(buf, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out != "encoded" {
		t.Errorf("decoded %q, want encoded", out)
	}
	buf.Free()
}

// TestEmptyCodecMarshalErrorStillReturnsANonNilBuffer covers the error path: the
// concrete emptyBuffer type keeps the interface non-nil while the error is set.
func TestEmptyCodecMarshalErrorStillReturnsANonNilBuffer(t *testing.T) {
	boom := errors.New("boom")
	c := emptyCodec{Codec: stubEncodingCodec{
		name:    "stub",
		marshal: func(any) ([]byte, error) { return nil, boom },
	}}

	buf, err := c.Marshal("x")
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if buf == nil {
		t.Error("Marshal returned a nil interface on error")
	}
	if got := len(buf.ReadOnlyData()); got != 0 {
		t.Errorf("buffer length = %d, want 0", got)
	}
	if _, ok := buf.(emptyBuffer); !ok {
		t.Errorf("buffer is %T, want emptyBuffer", buf)
	}
}

// TestProcessRegistryLowercasesOnInsert covers the package registry: names are
// stored lowercased, lookups are exact, and a later entry replaces an earlier one.
func TestProcessRegistryLowercasesOnInsert(t *testing.T) {
	first := stubTransportCodec{name: "Stub-Codec"}
	RegisterCodec(first)
	if got := GetCodec("Stub-Codec"); got != nil {
		t.Error("GetCodec found an entry under the original case")
	}
	if got := GetCodec("stub-codec"); got == nil {
		t.Fatal("GetCodec missed the lowercased entry")
	}

	second := stubTransportCodec{name: "stub-codec"}
	RegisterCodec(second)
	if got := GetCodec("stub-codec"); got == nil {
		t.Error("GetCodec missed the replacement")
	}
	if got := GetCodec("missing"); got != nil {
		t.Errorf("GetCodec(missing) = %v, want nil", got)
	}
}
