package encoding

import (
	"testing"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

// TestGetCodecReturnsOneProtoCodec covers the accessor: every subtype resolves to
// the same proto codec, and it reports the package name.
func TestGetCodecReturnsOneProtoCodec(t *testing.T) {
	first := GetCodec(Name)
	second := GetCodec("something-else")
	if first.Name() != Name {
		t.Errorf("Name() = %q, want %q", first.Name(), Name)
	}
	if first != second {
		t.Error("GetCodec returned two different codecs")
	}
}

// TestMarshalUsesProtoForProtoMessages covers the protobuf branch, and proves the
// bytes can be read back.
func TestMarshalUsesProtoForProtoMessages(t *testing.T) {
	in := &api.EchoRequest{Message: "hi"}
	b, err := Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out api.EchoRequest
	if err := Unmarshal(b, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Message != in.Message {
		t.Errorf("round trip = %q, want %q", out.Message, in.Message)
	}
}

// TestMarshalRejectsNonProtoValues covers the symmetry with the transport codec:
// grpcx carries protobuf only, so a plain Go value is refused rather than encoded
// as JSON. The status code is checked, not just the error, because the transport
// reports Unimplemented up the call stack.
func TestMarshalRejectsNonProtoValues(t *testing.T) {
	_, err := Marshal(map[string]string{"k": "v"})
	if got := status.Code(err); got != codes.Unimplemented {
		t.Fatalf("Marshal(map) code = %v, want Unimplemented (err = %v)", got, err)
	}

	var out map[string]string
	err = Unmarshal([]byte(`{"k":"v"}`), &out)
	if got := status.Code(err); got != codes.Unimplemented {
		t.Fatalf("Unmarshal(map) code = %v, want Unimplemented (err = %v)", got, err)
	}
}

// TestMarshalReportsAnUnencodableValue covers a value neither branch can encode.
func TestMarshalReportsAnUnencodableValue(t *testing.T) {
	if _, err := Marshal(func() {}); err == nil {
		t.Error("Marshal of a func returned no error")
	}
}

// TestUnmarshalRejectsGarbage covers a payload the proto codec cannot read.
func TestUnmarshalRejectsGarbage(t *testing.T) {
	var out api.EchoRequest
	if err := Unmarshal([]byte{0xff, 0xff, 0xff}, &out); err == nil {
		t.Error("Unmarshal of garbage returned no error")
	}
}
