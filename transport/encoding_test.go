package transport

import (
	"testing"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc/codes"
)

// TestEmptyBufferIsAReadOnlyViewOfForeignBytes covers the adapter every
// caller-registered codec goes through: the bytes are read as given and Free
// does nothing, because they never came from the frame pool.
func TestEmptyBufferIsAReadOnlyViewOfForeignBytes(t *testing.T) {
	b := emptyBuffer([]byte{0x01, 0x02})
	if got := b.ReadOnlyData(); len(got) != 2 || got[0] != 0x01 || got[1] != 0x02 {
		t.Fatalf("ReadOnlyData = %v, want the same bytes", got)
	}
	b.Free()
	if got := b.ReadOnlyData(); len(got) != 2 {
		t.Errorf("bytes are gone after Free: %v", got)
	}
}

// TestDefaultCodecRoundTripsAProtoMessage covers the pooled path: Marshal hands
// out a pool buffer sized by proto.Size and Unmarshal decodes it in place.
func TestDefaultCodecRoundTripsAProtoMessage(t *testing.T) {
	c := defaultCodec{}
	req := &api.EchoRequest{Message: "hi"}
	b, err := c.Marshal(req)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	defer b.Free()
	var out api.EchoRequest
	if err := c.Unmarshal(b, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Message != "hi" {
		t.Errorf("Message = %q, want hi", out.Message)
	}
}

// TestDefaultCodecRefusesEveryNonProtoValue covers the single wire format rule:
// a value that is not a proto.Message is rejected in both directions rather than
// encoded some other way.
func TestDefaultCodecRefusesEveryNonProtoValue(t *testing.T) {
	c := defaultCodec{}
	b, err := c.Marshal("not a message")
	if statusCode(err) != codes.Unimplemented {
		t.Fatalf("Marshal code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
	if b != nil {
		t.Errorf("Marshal returned %v alongside the error, want nil", b)
	}
	if err := c.Unmarshal(newCountedBuffer([]byte{0x01}), "not a message"); statusCode(err) != codes.Unimplemented {
		t.Errorf("Unmarshal code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
}

// TestDefaultCodecNameIsTheBuiltInSubtype covers the key the registry holds the
// built-in entry under.
func TestDefaultCodecNameIsTheBuiltInSubtype(t *testing.T) {
	if got := (&defaultCodec{}).Name(); got != encoding.Name {
		t.Errorf("Name = %q, want %q", got, encoding.Name)
	}
}

// TestEmptyCodecHandsEveryValueToTheEmbeddedCodec covers the wrapping rule: a
// proto.Message takes the same path as any other value, so a custom encoding
// sees the message itself rather than a protobuf rendering of it.
func TestEmptyCodecHandsEveryValueToTheEmbeddedCodec(t *testing.T) {
	inner := &byteCodec{name: "custom", marshal: []byte{0x01}}
	c := &emptyCodec{inner}
	req := &api.EchoRequest{Message: "hi"}
	b, err := c.Marshal(req)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if len(inner.marshaled) != 1 || inner.marshaled[0] != req {
		t.Fatalf("embedded codec saw %v, want the request itself", inner.marshaled)
	}
	if got := b.ReadOnlyData(); len(got) != 1 || got[0] != 0x01 {
		t.Errorf("ReadOnlyData = %v, want the embedded codec's bytes", got)
	}
	b.Free()
}

// TestEmptyCodecNameComesFromTheEmbeddedCodec covers lookup: an entry advertises
// the name its underlying encoding.Codec reports.
func TestEmptyCodecNameComesFromTheEmbeddedCodec(t *testing.T) {
	c := &emptyCodec{&byteCodec{name: "custom"}}
	if got := c.Name(); got != "custom" {
		t.Errorf("Name = %q, want custom", got)
	}
}

// TestEmptyCodecMarshalKeepsTheInterfaceNonNilOnError covers the shape callers
// depend on: the concrete type emptyBuffer keeps the interface non-nil even when
// the embedded codec failed and the bytes are nil.
func TestEmptyCodecMarshalKeepsTheInterfaceNonNilOnError(t *testing.T) {
	c := &emptyCodec{&byteCodec{name: "custom", err: status.Internal.Err()}}
	b, err := c.Marshal(&api.Empty{})
	if statusCode(err) != codes.Internal {
		t.Fatalf("Marshal code = %v, want Internal (err = %v)", statusCode(err), err)
	}
	if b == nil {
		t.Error("Marshal returned a nil Buffer alongside the error")
	}
}

// TestEmptyCodecUnmarshalPassesTheBytes covers the decode side: the embedded
// codec receives the buffer's bytes and ownership stays with the caller.
func TestEmptyCodecUnmarshalPassesTheBytes(t *testing.T) {
	c := &emptyCodec{&byteCodec{name: "custom"}}
	b := newCountedBuffer([]byte{0x01, 0x02})
	if err := c.Unmarshal(b, &api.EchoRequest{}); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if b.frees != 0 {
		t.Errorf("buffer freed %d times, want 0: Unmarshal only reads", b.frees)
	}
}

// TestProcessWideRegistryLowercasesTheKey covers the insert side of the
// process-wide registry: a codec registered under a mixed-case name is found by
// its lowercase spelling, which is the form a header carries.
func TestProcessWideRegistryLowercasesTheKey(t *testing.T) {
	name := "test-lowercase"
	RegisterCodec(&fixedCodec{name: "Test-LowerCase"})
	if got := GetCodec(name); got == nil {
		t.Fatalf("GetCodec(%q) = nil, want the registered codec", name)
	} else if got.Name() != "Test-LowerCase" {
		t.Errorf("registered Name = %q, want the original spelling", got.Name())
	}
	if got := GetCodec("Test-LowerCase"); got != nil {
		t.Errorf("GetCodec of the original spelling = %v, want nil: the map holds lowercase keys", got)
	}
}

// TestProcessWideRegistryReplacesAnEarlierEntry covers the documented last-wins
// rule.
func TestProcessWideRegistryReplacesAnEarlierEntry(t *testing.T) {
	name := "test-replace"
	RegisterCodec(&fixedCodec{name: name, marshal: []byte{0x01}})
	RegisterCodec(&fixedCodec{name: name, marshal: []byte{0x02}})
	got := GetCodec(name)
	if got == nil {
		t.Fatal("GetCodec returned nil after two registrations")
	}
	b, err := got.Marshal(&api.Empty{})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(b.ReadOnlyData()) != "\x02" {
		t.Errorf("bytes = %x, want 02: the later registration wins", b.ReadOnlyData())
	}
}

// TestProcessWideRegistryMissReturnsNil covers the lookup miss: the process-wide
// registry reports nothing rather than substituting an entry.
func TestProcessWideRegistryMissReturnsNil(t *testing.T) {
	if got := GetCodec("test-never-registered"); got != nil {
		t.Errorf("GetCodec = %v, want nil", got)
	}
}
