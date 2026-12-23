package encoding

import (
	"errors"
	"testing"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/mem"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// testCodecV1 records calls and supplies deterministic byte-slice transformations.
type testCodecV1 struct {
	name      string
	marshal   func(any) ([]byte, error)
	unmarshal func([]byte, any) error
}

func (c testCodecV1) Name() string { return c.name }
func (c testCodecV1) Marshal(v any) ([]byte, error) {
	if c.marshal != nil {
		return c.marshal(v)
	}
	return []byte(v.(string)), nil
}
func (c testCodecV1) Unmarshal(p []byte, v any) error {
	if c.unmarshal != nil {
		return c.unmarshal(p, v)
	}
	*(v.(*string)) = string(p)
	return nil
}

// testCodecV2 makes registrations distinguishable and optionally records custom
// marshal and unmarshal behavior without changing the default test round trip.
type testCodecV2 struct {
	name      string
	marshal   func(any) (mem.Buffer, error)
	unmarshal func(mem.Buffer, any) error
}

func (c *testCodecV2) Name() string { return c.name }
func (c *testCodecV2) Marshal(v any) (mem.Buffer, error) {
	if c.marshal != nil {
		return c.marshal(v)
	}
	b := mem.GetBuf(len(v.(string)))
	copy(b.ReadOnlyData(), v.(string))
	return b, nil
}
func (c *testCodecV2) Unmarshal(b mem.Buffer, v any) error {
	if c.unmarshal != nil {
		return c.unmarshal(b, v)
	}
	*(v.(*string)) = string(b.ReadOnlyData())
	return nil
}

// testBuffer is an unpooled buffer that records whether a codec freed its input.
type testBuffer struct {
	data  []byte
	freed int
}

func (b *testBuffer) Free()                { b.freed++ }
func (b *testBuffer) ReadOnlyData() []byte { return b.data }

// preserveRegistry restores only keys a test touches, leaving unrelated global
// registrations intact. Registry tests never run in parallel by design.
func preserveRegistry(t *testing.T, names ...string) {
	t.Helper()
	type entry struct {
		codec CodecV2
		ok    bool
	}
	saved := make(map[string]entry, len(names))
	for _, name := range names {
		saved[name] = entry{codec: registeredCodecs[name], ok: registeredCodecs[name] != nil}
	}
	t.Cleanup(func() {
		for _, name := range names {
			if saved[name].ok {
				registeredCodecs[name] = saved[name].codec
			} else {
				delete(registeredCodecs, name)
			}
		}
	})
}

func TestStdCodecRoundTripsProtobuf(t *testing.T) {
	for _, codec := range []Codec{stdCodec{}} {
		if got := codec.Name(); got != Name {
			t.Fatalf("Name = %q, want %q", got, Name)
		}
		wire, err := codec.Marshal(&api.EchoRequest{Message: "v1"})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		var out api.EchoRequest
		if err := codec.Unmarshal(wire, &out); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if out.Message != "v1" {
			t.Errorf("Message = %q, want v1", out.Message)
		}
		if status.Code(codec.Unmarshal(nil, new(string))) != codes.Unimplemented {
			t.Error("non-protobuf Unmarshal did not return Unimplemented")
		}
		if _, err := codec.Marshal("not protobuf"); status.Code(err) != codes.Unimplemented {
			t.Errorf("non-protobuf Marshal code = %v, want Unimplemented", status.Code(err))
		}
	}
}

func TestDefaultCodecV2RoundTripsPooledProtobuf(t *testing.T) {
	codec := GetCodec("not-registered")
	if _, ok := codec.(*stdCodecV2); !ok {
		t.Fatalf("unknown lookup returned %T, want built-in protobuf fallback", codec)
	}
	if got := codec.Name(); got != Name {
		t.Errorf("fallback Name = %q, want %q", got, Name)
	}
	b, err := codec.Marshal(&api.EchoRequest{Message: "v2"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if b == nil {
		t.Fatal("Marshal returned a nil buffer")
	}
	defer b.Free()
	want, err := proto.Marshal(&api.EchoRequest{Message: "v2"})
	if err != nil {
		t.Fatalf("reference Marshal: %v", err)
	}
	if got := b.ReadOnlyData(); !proto.Equal(&api.EchoRequest{Message: "v2"}, mustEcho(t, got)) || len(got) != len(want) {
		t.Errorf("wire bytes = %v, want protobuf encoding %v", got, want)
	}
	var out api.EchoRequest
	if err := codec.Unmarshal(b, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Message != "v2" {
		t.Errorf("Message = %q, want v2", out.Message)
	}
	if _, err := codec.Marshal(struct{}{}); status.Code(err) != codes.Unimplemented {
		t.Errorf("non-protobuf Marshal code = %v, want Unimplemented", status.Code(err))
	}
	if err := codec.Unmarshal(b, new(string)); status.Code(err) != codes.Unimplemented {
		t.Errorf("non-protobuf Unmarshal code = %v, want Unimplemented", status.Code(err))
	}
}

func TestPackageCodecFunctionsUseBuiltinProtoFallback(t *testing.T) {
	preserveRegistry(t, Name)
	delete(registeredCodecs, Name)

	want := &api.CallOptions{StreamID: 17, FullMethodName: "/api.EchoService/Echo"}
	b, err := Marshal(want)
	if err != nil {
		t.Fatalf("Marshal through fallback: %v", err)
	}
	if b == nil {
		t.Fatal("Marshal through fallback returned a nil buffer")
	}
	defer b.Free()
	var got api.CallOptions
	if err := Unmarshal(b, &got); err != nil {
		t.Fatalf("Unmarshal through fallback: %v", err)
	}
	if !proto.Equal(&got, want) {
		t.Errorf("round trip = %v, want %v", &got, want)
	}
}

func TestPackageCodecFunctionsResolveCurrentProtoRegistration(t *testing.T) {
	preserveRegistry(t, Name)
	newCodec := func(prefix string) *testCodecV2 {
		return &testCodecV2{
			name: Name,
			marshal: func(v any) (mem.Buffer, error) {
				return newEmptyBuffer([]byte(prefix + v.(string))), nil
			},
			unmarshal: func(b mem.Buffer, v any) error {
				*(v.(*string)) = prefix + string(b.ReadOnlyData())
				return nil
			},
		}
	}

	RegisterCodecV2(newCodec("first:"))
	b, err := Marshal("request")
	if err != nil {
		t.Fatalf("first Marshal: %v", err)
	}
	if got := string(b.ReadOnlyData()); got != "first:request" {
		t.Errorf("first payload = %q, want first:request", got)
	}
	b.Free()

	RegisterCodecV2(newCodec("second:"))
	b, err = Marshal("request")
	if err != nil {
		t.Fatalf("second Marshal: %v", err)
	}
	if got := string(b.ReadOnlyData()); got != "second:request" {
		t.Errorf("replacement payload = %q, want second:request", got)
	}
	b.Free()

	input := &testBuffer{data: []byte("reply")}
	var decoded string
	if err := Unmarshal(input, &decoded); err != nil {
		t.Fatalf("replacement Unmarshal: %v", err)
	}
	if decoded != "second:reply" {
		t.Errorf("decoded = %q, want second:reply", decoded)
	}
	if input.freed != 0 {
		t.Errorf("Unmarshal freed its borrowed input %d times", input.freed)
	}
}

func TestPackageCodecFunctionsPropagateErrors(t *testing.T) {
	preserveRegistry(t, Name)
	boom := errors.New("codec failure")
	RegisterCodecV2(&testCodecV2{
		name: Name,
		marshal: func(any) (mem.Buffer, error) {
			return nil, boom
		},
		unmarshal: func(mem.Buffer, any) error {
			return boom
		},
	})

	b, err := Marshal("request")
	if !errors.Is(err, boom) {
		t.Errorf("Marshal error = %v, want codec failure", err)
	}
	if b != nil {
		t.Error("failed Marshal returned a buffer")
	}
	input := &testBuffer{data: []byte("reply")}
	if err := Unmarshal(input, new(string)); !errors.Is(err, boom) {
		t.Errorf("Unmarshal error = %v, want codec failure", err)
	}
	if input.freed != 0 {
		t.Errorf("failed Unmarshal freed its borrowed input %d times", input.freed)
	}
}

func mustEcho(t *testing.T, wire []byte) *api.EchoRequest {
	t.Helper()
	var out api.EchoRequest
	if err := proto.Unmarshal(wire, &out); err != nil {
		t.Fatalf("decode protobuf: %v", err)
	}
	return &out
}

func TestRegisterCodecV2LowercasesAndReplaces(t *testing.T) {
	preserveRegistry(t, "custom-v2")
	first := &testCodecV2{name: "Custom-V2"}
	second := &testCodecV2{name: "CUSTOM-V2"}
	RegisterCodecV2(first)
	RegisterCodecV2(second)
	if got := GetCodec("custom-v2"); got != second {
		t.Errorf("lookup returned %p, want replacement %p", got, second)
	}
	if got := GetCodec("CUSTOM-V2"); got == second {
		t.Error("lookup unexpectedly lowercased its argument")
	}
	b, err := GetCodec("custom-v2").Marshal("payload")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out string
	if err := second.Unmarshal(b, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	b.Free()
	if out != "payload" {
		t.Errorf("round trip = %q, want payload", out)
	}
}

func TestRegisterCodecV1AdaptsBytesAndOwnership(t *testing.T) {
	preserveRegistry(t, "custom-v1")
	RegisterCodecV1(testCodecV1{name: "Custom-V1"})
	codec := GetCodec("custom-v1")
	adapter, ok := codec.(*stdCodecV1)
	if !ok {
		t.Fatalf("registered codec is %T, want *stdCodecV1", codec)
	}
	b, err := adapter.Marshal("payload")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if got := string(b.ReadOnlyData()); got != "payload" {
		t.Errorf("payload = %q, want payload", got)
	}
	b.Free()
	var out string
	if err := adapter.Unmarshal(b, &out); err != nil {
		t.Fatalf("Unmarshal after no-op Free: %v", err)
	}
	if out != "payload" {
		t.Errorf("round trip = %q, want payload", out)
	}
}

func TestStdCodecV1PropagatesErrorsWithoutBuffer(t *testing.T) {
	boom := errors.New("boom")
	codec := stdCodecV1{Codec: testCodecV1{
		name:    "errors",
		marshal: func(any) ([]byte, error) { return nil, boom },
	}}
	b, err := codec.Marshal("x")
	if !errors.Is(err, boom) {
		t.Errorf("Marshal error = %v, want boom", err)
	}
	if b != nil {
		t.Error("failed Marshal returned a buffer")
	}
}

func TestStdCodecV1AdapterNameFollowsInnerCodec(t *testing.T) {
	adapter := stdCodecV1{Codec: testCodecV1{name: "Inner-Name"}}
	if got := adapter.Name(); got != "Inner-Name" {
		t.Errorf("Name = %q, want the inner codec name", got)
	}
}

func TestStdCodecV2ReleasesBufferWhenMarshalFails(t *testing.T) {
	invalid := &api.CallOptions{Desc: string([]byte{0xff, 0xfe})}
	b, err := defaultCodecV2.Marshal(invalid)
	if err == nil {
		t.Fatal("Marshal accepted a message with invalid UTF-8")
	}
	if b != nil {
		t.Error("failed Marshal returned a buffer")
	}
}

func TestRegistrationRejectsNilByPanicking(t *testing.T) {
	t.Run("v1", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Error("RegisterCodecV1(nil) did not panic")
			}
		}()
		RegisterCodecV1(nil)
	})
	t.Run("v2", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Error("RegisterCodecV2(nil) did not panic")
			}
		}()
		RegisterCodecV2(nil)
	})
}
