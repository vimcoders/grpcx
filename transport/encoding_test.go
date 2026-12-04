package transport

import (
	"testing"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

func TestDefaultCodecRoundTripsProto(t *testing.T) {
	codec := &defaultCodec{}
	buffer, err := codec.Marshal(&api.EchoRequest{Message: "hello"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	defer buffer.Free()
	if _, ok := buffer.(defaultBuffer); !ok {
		t.Errorf("Marshal returned %T, want defaultBuffer", buffer)
	}
	var request api.EchoRequest
	if err := codec.Unmarshal(buffer, &request); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if request.Message != "hello" {
		t.Errorf("Message = %q, want hello", request.Message)
	}
}

func TestDefaultCodecRejectsNonProto(t *testing.T) {
	codec := &defaultCodec{}
	if _, err := codec.Marshal(struct{}{}); status.Code(err) != codes.Unimplemented {
		t.Errorf("Marshal code = %v, want Unimplemented", status.Code(err))
	}
	if err := codec.Unmarshal(emptyBuffer{}, &struct{}{}); status.Code(err) != codes.Unimplemented {
		t.Errorf("Unmarshal code = %v, want Unimplemented", status.Code(err))
	}
}

func TestEmptyCodecDelegatesEveryValue(t *testing.T) {
	codec := emptyCodec{Codec: staticEncoding{name: "custom", data: []byte("value")}}
	buffer, err := codec.Marshal(struct{}{})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded []byte
	if err := codec.Unmarshal(buffer, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if string(decoded) != "value" {
		t.Errorf("decoded = %q, want value", decoded)
	}
}

func TestPackageCodecRegistryLowercasesNames(t *testing.T) {
	codec := &emptyCodec{Codec: staticEncoding{name: "TestMixedCase"}}
	RegisterCodec(codec)
	t.Cleanup(func() { delete(registeredCodecs, "testmixedcase") })
	if got := GetCodec("testmixedcase"); got != codec {
		t.Errorf("lowercase lookup returned %p, want %p", got, codec)
	}
	if got := GetCodec("TestMixedCase"); got != nil {
		t.Errorf("mixed-case lookup returned %T, want nil", got)
	}
}
