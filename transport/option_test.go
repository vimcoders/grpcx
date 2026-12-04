package transport

import (
	"testing"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

func TestCallOptionsMergeRules(t *testing.T) {
	header := &api.CallOptions{StreamID: 7, FullMethodName: "/old", Timeout: 12, Metadatas: []string{"first", "1"}, EncodingName: "old"}
	(&CallOptions{StreamID: 9, FullMethodName: "/new", Metadatas: []string{"second", "2"}, EncodingName: "new"}).apply(header)
	if header.StreamID != 7 || header.FullMethodName != "/new" || header.Timeout != 12 || header.EncodingName != "new" {
		t.Errorf("merged header = %+v", header)
	}
	if len(header.Metadatas) != 4 || header.Metadatas[2] != "second" {
		t.Errorf("Metadatas = %v, want both pairs in order", header.Metadatas)
	}

	got := mergedCallOptions(&CallOptions{FullMethodName: "/first", Timeout: 20}, &CallOptions{FullMethodName: "/second"})
	if got.FullMethodName != "/second" || got.Timeout != 20 {
		t.Errorf("ordered merge = %+v", got)
	}
}

func TestWithCallOptionsCopiesCompleteHeader(t *testing.T) {
	input := &api.CallOptions{Service: "svc", FullMethodName: "/svc/Method", Timeout: 50, Metadatas: []string{"key", "value"}, Code: 4, Desc: "failed", StreamID: 11, EncodingName: "custom"}
	got := mergedCallOptions(WithCallOptions(input))
	if got.Service != input.Service || got.FullMethodName != input.FullMethodName || got.Timeout != input.Timeout || got.Code != input.Code || got.Desc != input.Desc || got.StreamID != input.StreamID || got.EncodingName != input.EncodingName || len(got.Metadatas) != 2 {
		t.Errorf("copied header = %+v, want %+v", got, input)
	}
}

func TestDecodeCallOptionsRejectsMalformedHeader(t *testing.T) {
	header := &testBuffer{data: []byte{0xff}}
	decoded, err := decodeCallOptions(&sliceRecver{buffers: []Buffer{header}}, &defaultCodec{})
	if decoded != nil || status.Code(err) != codes.InvalidArgument {
		t.Errorf("decode = %+v, %v; want nil, InvalidArgument", decoded, err)
	}
	if header.freed != 1 {
		t.Errorf("header freed %d times, want 1", header.freed)
	}
}

func TestDefaultOptionsKeepBuiltinProtoFirst(t *testing.T) {
	opts := DefaultOptions()
	WithCodec(staticEncoding{name: encoding.Name, data: []byte("custom")})(&opts)
	WithCodec(staticEncoding{name: "custom", data: []byte("value")})(&opts)

	codec, err := opts.GetCodec(encoding.Name)
	if err != nil {
		t.Fatalf("GetCodec(proto): %v", err)
	}
	if _, ok := codec.(*defaultCodec); !ok {
		t.Errorf("proto codec = %T, want *defaultCodec", codec)
	}
	custom, err := opts.GetCodec("custom")
	if err != nil {
		t.Fatalf("GetCodec(custom): %v", err)
	}
	buffer, err := custom.Marshal(struct{}{})
	if err != nil {
		t.Fatalf("custom Marshal: %v", err)
	}
	if _, ok := buffer.(emptyBuffer); !ok || string(buffer.ReadOnlyData()) != "value" {
		t.Errorf("custom buffer = %T %q", buffer, buffer.ReadOnlyData())
	}
	if _, err := opts.GetCodec("missing"); status.Code(err) != codes.Unimplemented {
		t.Errorf("missing codec code = %v, want Unimplemented", status.Code(err))
	}
}

func TestSenderSendWritesHeaderAndPayload(t *testing.T) {
	recorder := &recordingSender{}
	s := sender{Options: DefaultOptions(), Sender: recorder}
	err := s.send(&api.EchoRequest{Message: "hello"}, &CallOptions{StreamID: 4, FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: encoding.Name})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	frames := recorder.sentFrames()
	if len(frames) != 2 {
		t.Fatalf("Send wrote %d frames, want 2", len(frames))
	}
	header := &api.CallOptions{}
	if err := (&defaultCodec{}).Unmarshal(emptyBuffer(frames[0]), header); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	request := &api.EchoRequest{}
	if err := (&defaultCodec{}).Unmarshal(emptyBuffer(frames[1]), request); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if header.StreamID != 4 || header.FullMethodName != api.EchoService_Echo_FullMethodName || request.Message != "hello" {
		t.Errorf("header/body = %+v / %q", header, request.Message)
	}
}

func TestSenderRejectsUnknownBodyCodecBeforeWriting(t *testing.T) {
	recorder := &recordingSender{}
	s := sender{Options: DefaultOptions(), Sender: recorder}
	err := s.send(&api.EchoRequest{}, &CallOptions{EncodingName: "missing"})
	if status.Code(err) != codes.Unimplemented || len(recorder.sentFrames()) != 0 {
		t.Errorf("send error/frames = %v/%d, want Unimplemented/0", err, len(recorder.sentFrames()))
	}
}

func TestZeroOptionsRestoreDefaults(t *testing.T) {
	opts := Options{}
	WithMaxStreams(0)(&opts)
	WithTimeout(0)(&opts)
	WithReadTimeout(0)(&opts)
	WithWriteTimeout(0)(&opts)
	if opts.maxStreams != defaultMaxStreams || opts.timeout != defaultTimeout || opts.readTimeout != defaultReadTimeout || opts.writeTimeout != defaultWriteTimeout {
		t.Errorf("zero-value options did not restore defaults: %+v", opts)
	}
}
