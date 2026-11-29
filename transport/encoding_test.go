package transport

import (
	"testing"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// namedEncodingCodec is an encoding.Codec whose content-subtype the test chooses,
// so registry lookups can be driven by names that do not collide with a shared
// fixture.
type namedEncodingCodec struct {
	name string
	out  []byte
}

// Name implements encoding.Codec.
func (c namedEncodingCodec) Name() string {
	return c.name
}

// Marshal implements encoding.Codec.
func (c namedEncodingCodec) Marshal(any) ([]byte, error) {
	return c.out, nil
}

// Unmarshal implements encoding.Codec.
func (c namedEncodingCodec) Unmarshal([]byte, any) error {
	return nil
}

// namedProcessCodec is the transport.Codec shape the process-wide registry takes.
type namedProcessCodec struct {
	name string
	out  []byte
}

// Name implements Codec.
func (c namedProcessCodec) Name() string {
	return c.name
}

// Marshal implements Codec.
func (c namedProcessCodec) Marshal(any) (Buffer, error) {
	return emptyBuffer(c.out), nil
}

// Unmarshal implements Codec.
func (c namedProcessCodec) Unmarshal(Buffer, any) error {
	return nil
}

// TestDefaultCodecNamesTheBuiltInSubtype covers the key the registry holds the
// built-in entry under: the header carries the same string, so a lookup of it has
// to hit.
func TestDefaultCodecNamesTheBuiltInSubtype(t *testing.T) {
	c := &defaultCodec{}
	if got := c.Name(); got != encoding.Name {
		t.Errorf("Name() = %q, want %q", got, encoding.Name)
	}
}

// TestDefaultCodecPoolsProtoMessages covers the batching-off path: a proto.Message
// is marshalled into a buffer the pool owns, so Free is meaningful.
func TestDefaultCodecPoolsProtoMessages(t *testing.T) {
	c := &defaultCodec{}
	b, err := c.Marshal(&api.EchoResponse{Message: "hi"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, ok := b.(defaultBuffer); !ok {
		t.Fatalf("buffer is %T, want defaultBuffer from the pool", b)
	}
	b.Free()
}

// TestDefaultCodecRoundTripsProtoMessages covers symmetry: the bytes Marshal
// wrote come back through Unmarshal, and the buffer is left to the caller.
func TestDefaultCodecRoundTripsProtoMessages(t *testing.T) {
	c := &defaultCodec{}
	b, err := c.Marshal(&api.EchoResponse{Message: "hi"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	defer b.Free()
	var out api.EchoResponse
	if err := c.Unmarshal(b, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Message != "hi" {
		t.Errorf("round trip = %q, want hi", out.Message)
	}
}

// TestDefaultCodecRefusesNonProtoValues covers the refusal in both directions:
// the built-in entry carries no encoding for a plain Go value, so it reports
// Unimplemented instead of picking one.
func TestDefaultCodecRefusesNonProtoValues(t *testing.T) {
	c := &defaultCodec{}
	if _, err := c.Marshal(map[string]string{"k": "v"}); status.Code(err) != codes.Unimplemented {
		t.Errorf("Marshal(map) = %v, want Unimplemented", err)
	}
	var out map[string]string
	if err := c.Unmarshal(emptyBuffer([]byte(`{"k":"v"}`)), &out); status.Code(err) != codes.Unimplemented {
		t.Errorf("Unmarshal(map) = %v, want Unimplemented", err)
	}
}

// TestDefaultCodecRejectsGarbage covers a payload protobuf cannot read: the error
// comes back as itself, not as a status.
func TestDefaultCodecRejectsGarbage(t *testing.T) {
	c := &defaultCodec{}
	var out api.EchoRequest
	if err := c.Unmarshal(emptyBuffer([]byte{0xff, 0xff}), &out); err == nil {
		t.Error("Unmarshal of garbage returned no error")
	}
}

// TestEmptyCodecDelegatesProtoMessages covers the difference from defaultCodec:
// a proto.Message is handed to the embedded codec, not special-cased, so a custom
// wire format sees it too.
func TestEmptyCodecDelegatesProtoMessages(t *testing.T) {
	c := emptyCodec{fixedCodec{out: []byte("M")}}
	b, err := c.Marshal(&api.EchoResponse{Message: "hi"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if got := string(b.ReadOnlyData()); got != "M" {
		t.Errorf("payload = %q, want the embedded codec's M", got)
	}
}

// TestEmptyCodecNeverPools covers the unpooled guarantee: the buffer is an
// emptyBuffer even when the embedded codec is the proto one, so a frame queued in
// the pending batch cannot be recycled before the flush writes it.
func TestEmptyCodecNeverPools(t *testing.T) {
	c := emptyCodec{protoCodec()}
	b, err := c.Marshal(&api.EchoResponse{Message: "hi"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, ok := b.(emptyBuffer); !ok {
		t.Fatalf("buffer is %T, want emptyBuffer", b)
	}
	b.Free()
}

// TestEmptyCodecNamesTheEmbeddedCodec covers the lookup key: the wrapper reports
// the name of the codec it adapts, so a header naming that subtype resolves to
// it.
func TestEmptyCodecNamesTheEmbeddedCodec(t *testing.T) {
	c := emptyCodec{fixedCodec{}}
	if got := c.Name(); got != "fixed" {
		t.Errorf("Name() = %q, want fixed", got)
	}
}

// TestEmptyCodecReportsMarshalError covers the contract send relies on: an error
// still comes back with a non-nil Buffer, so the caller can free the result
// without a nil check.
func TestEmptyCodecReportsMarshalError(t *testing.T) {
	boom := status.Unavailable.Err()
	c := emptyCodec{fixedCodec{err: boom}}
	b, err := c.Marshal(&api.EchoRequest{})
	if err == nil {
		t.Fatal("Marshal returned no error")
	}
	if b == nil {
		t.Fatal("Marshal returned a nil Buffer alongside its error")
	}
	if len(b.ReadOnlyData()) != 0 {
		t.Errorf("buffer is %d bytes, want none", len(b.ReadOnlyData()))
	}
}

// TestEmptyCodecUnmarshalLeavesOwnershipWithTheCaller covers delegation on the
// read side: the wrapper never frees the buffer it was handed.
func TestEmptyCodecUnmarshalLeavesOwnershipWithTheCaller(t *testing.T) {
	b := countingPayload([]byte{})
	c := emptyCodec{fixedCodec{}}
	if err := c.Unmarshal(b, &api.EchoRequest{}); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got := b.freeCount(); got != 0 {
		t.Errorf("buffer freed %d times, want 0", got)
	}
}

// TestEmptyBufferFreeIsANoOp covers the pool boundary: bytes no pool owns must
// survive any number of Free calls.
func TestEmptyBufferFreeIsANoOp(t *testing.T) {
	b := emptyBuffer([]byte("x"))
	b.Free()
	b.Free()
	if got := string(b.ReadOnlyData()); got != "x" {
		t.Errorf("data = %q, want x", got)
	}
}

// TestGenerateDefaultCodecPicksByThreshold covers the single place the built-in
// entry is derived from: a positive threshold keeps every value off the pool, a
// non-positive one lets proto messages take a pooled buffer.
func TestGenerateDefaultCodecPicksByThreshold(t *testing.T) {
	cases := []struct {
		name    string
		bufsize int
		pooled  bool
	}{
		{"off", 0, true},
		{"on", 1, false},
		{"negative stays off", -1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := DefaultOptions()
			WithBufSize(c.bufsize)(&o)
			got := o.generateDefaultCodec()
			if c.pooled {
				if _, ok := got.(*defaultCodec); !ok {
					t.Fatalf("generateDefaultCodec() = %T, want *defaultCodec", got)
				}
				return
			}
			if _, ok := got.(*emptyCodec); !ok {
				t.Fatalf("generateDefaultCodec() = %T, want *emptyCodec", got)
			}
			if got.Name() != encoding.Name {
				t.Errorf("Name() = %q, want %q", got.Name(), encoding.Name)
			}
		})
	}
}

// TestRegisterCodecIsUnpooledWhateverTheThreshold covers the wrapping: a caller's
// codec is always an emptyCodec, so the batching threshold cannot change whether
// its bytes come from the pool.
func TestRegisterCodecIsUnpooledWhateverTheThreshold(t *testing.T) {
	cases := []struct {
		name    string
		bufsize int
	}{
		{"batching off", 0},
		{"batching on", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := DefaultOptions()
			WithBufSize(c.bufsize)(&o)
			o.RegisterCodec(fixedCodec{out: []byte("M")})
			if len(o.registeredCodecs) != 1 {
				t.Fatalf("registry holds %d entries, want 1", len(o.registeredCodecs))
			}
			if _, ok := o.registeredCodecs[0].(*emptyCodec); !ok {
				t.Fatalf("entry is %T, want *emptyCodec", o.registeredCodecs[0])
			}
		})
	}
}

// TestGetCodecResolvesBySubtype covers the lookup: the first entry advertising the
// subtype wins, and the comparison is exact.
func TestGetCodecResolvesBySubtype(t *testing.T) {
	o := DefaultOptions()
	o.RegisterCodec(namedEncodingCodec{name: "json", out: []byte("j")})
	o.RegisterCodec(namedEncodingCodec{name: "json", out: []byte("k")})

	got, err := o.GetCodec("json")
	if err != nil {
		t.Fatalf(`GetCodec("json"): %v`, err)
	}
	b, err := got.Marshal(nil)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if data := string(b.ReadOnlyData()); data != "j" {
		t.Errorf("resolved entry returned %q, want the first json entry's j", data)
	}

	if _, err := o.GetCodec("JSON"); status.Code(err) != codes.Unimplemented {
		t.Errorf(`GetCodec("JSON") = %v, want a miss: lookups are case-sensitive`, err)
	}
}

// TestGetCodecReportsAMiss covers the refusal without a fallback: a subtype the
// registry does not hold reports Unimplemented instead of another codec, so a
// peer can never make this side decode with a wire format it did not negotiate.
func TestGetCodecReportsAMiss(t *testing.T) {
	o := DefaultOptions()
	if _, err := o.GetCodec("json"); status.Code(err) != codes.Unimplemented {
		t.Errorf(`GetCodec("json") = %v, want Unimplemented`, err)
	}
	if _, err := o.GetCodec(""); status.Code(err) != codes.Unimplemented {
		t.Errorf(`GetCodec("") = %v, want Unimplemented: the empty subtype is not a name`, err)
	}
}

// TestProcessRegistryLowercasesTheKey covers the process-wide registry: it is
// keyed by the lowercased name, so an uppercase registration still resolves through
// the lowercase lookup, while a mixed-case lookup miss stays a miss.
func TestProcessRegistryLowercasesTheKey(t *testing.T) {
	RegisterCodec(namedProcessCodec{name: "MixCase", out: []byte("m")})
	if got := GetCodec("mixcase"); got == nil {
		t.Fatal(`GetCodec("mixcase") = nil, want the lowercased entry`)
	}
	if got := GetCodec("MixCase"); got != nil {
		t.Error(`GetCodec("MixCase") resolved, want a miss: the map holds lowercase keys`)
	}
}

// TestProcessRegistryMissReturnsNil covers the accessor's miss: an unregistered
// subtype comes back as nil, with no error to check.
func TestProcessRegistryMissReturnsNil(t *testing.T) {
	if got := GetCodec("nothing-registered-here"); got != nil {
		t.Errorf("GetCodec = %v, want nil", got)
	}
}

// TestProcessRegistryDoesNotFeedTheTransport covers the separation between the two
// registries: a codec published process-wide is not visible to a call, because a
// call resolves through Options, and mapping either way would silently change the
// wire format.
func TestProcessRegistryDoesNotFeedTheTransport(t *testing.T) {
	RegisterCodec(namedProcessCodec{name: "process-only", out: []byte("p")})
	o := DefaultOptions()
	if _, err := o.GetCodec("process-only"); status.Code(err) != codes.Unimplemented {
		t.Errorf("Options resolved a process-wide codec: %v", err)
	}
}

// TestProtoCodecIsTheBuiltInEntry is a guard for the fixture: the tests below
// compare against encoding.GetCodec(encoding.Name), and that has to be the proto
// codec the transport names.
func TestProtoCodecIsTheBuiltInEntry(t *testing.T) {
	if got := protoCodec().Name(); got != encoding.Name {
		t.Fatalf("protoCodec().Name() = %q, want %q", got, encoding.Name)
	}
	if _, err := protoCodec().Marshal(&api.Empty{}); err != nil {
		t.Fatalf("protoCodec().Marshal(proto) = %v, want protobuf", err)
	}
	if _, err := proto.Marshal(&api.Empty{}); err != nil {
		t.Fatalf("proto baseline: %v", err)
	}
}
