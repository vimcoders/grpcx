package transport

import (
	"errors"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

func TestCallOptionsMergeRules(t *testing.T) {
	header := &api.CallOptions{
		StreamID: 7, FullMethodName: "/old", Timeout: 12,
		Metadatas: []string{"first", "1"}, EncodingName: "old",
	}
	(&CallOptions{
		StreamID: 9, FullMethodName: "/new", Service: "service", Code: 3,
		Desc: "status", Metadatas: []string{"second", "2"}, EncodingName: "new",
	}).apply(header)
	if header.StreamID != 7 || header.FullMethodName != "/old" {
		t.Errorf("authoritative fields changed: %+v", header)
	}
	if header.Timeout != 12 || header.Service != "service" || header.Code != 3 || header.Desc != "status" || header.EncodingName != "new" {
		t.Errorf("ordinary fields did not merge: %+v", header)
	}
	if len(header.Metadatas) != 4 || header.Metadatas[2] != "second" {
		t.Errorf("Metadatas = %v, want both pairs in order", header.Metadatas)
	}

	got := mergedCallOptions(
		&CallOptions{FullMethodName: "/first", Timeout: 20},
		&CallOptions{FullMethodName: "/second"},
	)
	if got.FullMethodName != "/first" || got.Timeout != 20 {
		t.Errorf("ordered merge = %+v", got)
	}
}

func TestWithCallOptionsCopiesCompleteHeader(t *testing.T) {
	input := &api.CallOptions{
		Service: "svc", FullMethodName: "/svc/Method", Timeout: 50,
		Metadatas: []string{"key", "value"}, Code: 4, Desc: "failed",
		StreamID: 11, EncodingName: "custom",
	}
	got := mergedCallOptions(WithCallOptions(input))
	if got.Service != input.Service || got.FullMethodName != input.FullMethodName ||
		got.Timeout != input.Timeout || got.Code != input.Code || got.Desc != input.Desc ||
		got.StreamID != input.StreamID || got.EncodingName != input.EncodingName || len(got.Metadatas) != 2 {
		t.Errorf("copied header = %+v, want %+v", got, input)
	}
}

func TestOptionsDefaultsAndOverrides(t *testing.T) {
	first := DefaultOptions()
	second := DefaultOptions()
	WithMaxStreams(7)(&first)
	WithTimeout(2 * time.Second)(&first)
	WithReadTimeout(3 * time.Second)(&first)
	WithWriteTimeout(4 * time.Second)(&first)
	if first.maxStreams != 7 || first.Timeout() != 2*time.Second || first.readTimeout != 3*time.Second || first.writeTimeout != 4*time.Second {
		t.Errorf("overrides = %+v", first)
	}
	if second.maxStreams != defaultMaxStreams || second.Timeout() != defaultTimeout ||
		second.readTimeout != defaultReadTimeout || second.writeTimeout != defaultWriteTimeout || second.Keepalive() != defaultKeepalive {
		t.Errorf("independent defaults = %+v", second)
	}

	zero := Options{}
	WithMaxStreams(0)(&zero)
	WithTimeout(0)(&zero)
	WithReadTimeout(0)(&zero)
	WithWriteTimeout(0)(&zero)
	if zero.maxStreams != defaultMaxStreams || zero.timeout != defaultTimeout || zero.readTimeout != defaultReadTimeout || zero.writeTimeout != defaultWriteTimeout {
		t.Errorf("zero options did not restore defaults: %+v", zero)
	}
}

func TestWithCodecPublishesProcessWideV1Adapter(t *testing.T) {
	const name = "transport-option-static"
	opts := DefaultOptions()
	WithCodec(staticEncoding{name: name, data: []byte("value")})(&opts)
	codec := opts.GetCodec(name)
	if codec == nil || codec.Name() != name {
		t.Fatalf("GetCodec(%q) = %#v", name, codec)
	}
	buffer, err := codec.Marshal(struct{}{})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(buffer.ReadOnlyData()) != "value" {
		t.Errorf("payload = %q, want value", buffer.ReadOnlyData())
	}
	buffer.Free()
	var decoded []byte
	if err := encoding.GetCodec(name).Unmarshal(newTestBuffer([]byte("decoded")), &decoded); err != nil {
		t.Fatalf("Unmarshal through process registry: %v", err)
	}
	if string(decoded) != "decoded" {
		t.Errorf("decoded = %q, want decoded", decoded)
	}
	other := DefaultOptions()
	if got := other.GetCodec(name); got == nil || got.Name() != name {
		t.Error("independent Options did not see the process-wide registration")
	}
}

func TestSenderSendWritesHeaderAndPayload(t *testing.T) {
	recorder := &recordingSender{}
	s := sender{Options: DefaultOptions(), Sender: recorder}
	err := s.send(&api.EchoRequest{Message: "hello"}, &CallOptions{
		StreamID: 4, FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: encoding.Name,
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	frames := recorder.sentFrames()
	if len(frames) != 2 {
		t.Fatalf("Send wrote %d frames, want 2", len(frames))
	}
	header := decodeCallOptions(t, frames[0])
	request := &api.EchoRequest{}
	if err := encoding.GetCodec(encoding.Name).Unmarshal(newTestBuffer(frames[1]), request); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if header.StreamID != 4 || header.FullMethodName != api.EchoService_Echo_FullMethodName || request.Message != "hello" {
		t.Errorf("header/body = %+v / %q", header, request.Message)
	}
}

func TestSenderUnknownSubtypeUsesProtobufFallback(t *testing.T) {
	recorder := &recordingSender{}
	s := sender{Options: DefaultOptions(), Sender: recorder}
	if err := s.send(&api.EchoRequest{Message: "fallback"}, &CallOptions{StreamID: 9, EncodingName: "missing"}); err != nil {
		t.Fatalf("send with unknown subtype: %v", err)
	}
	frames := recorder.sentFrames()
	if len(frames) != 2 {
		t.Fatalf("Send wrote %d frames, want 2", len(frames))
	}
	request := &api.EchoRequest{}
	if err := encoding.GetCodec("missing").Unmarshal(newTestBuffer(frames[1]), request); err != nil {
		t.Fatalf("fallback decode: %v", err)
	}
	if request.Message != "fallback" {
		t.Errorf("Message = %q, want fallback", request.Message)
	}
}

func TestSenderMarshalFailureWritesNothing(t *testing.T) {
	recorder := &recordingSender{}
	s := sender{Options: DefaultOptions(), Sender: recorder}
	if err := s.send(nil, &CallOptions{EncodingName: encoding.Name}); status.Code(err) != codes.Unimplemented {
		t.Errorf("send(nil) code = %v, want Unimplemented", status.Code(err))
	}
	if calls := recorder.sentCalls(); len(calls) != 0 {
		t.Errorf("failed send made %d writes, want 0", len(calls))
	}
}

func TestSenderPropagatesWriteFailure(t *testing.T) {
	boom := errors.New("write")
	recorder := &recordingSender{err: boom}
	s := sender{Options: DefaultOptions(), Sender: recorder}
	if err := s.send(&api.EchoRequest{}, &CallOptions{}); !errors.Is(err, boom) {
		t.Errorf("send error = %v, want write failure", err)
	}
}

func TestSenderReportsHeaderMarshalFailure(t *testing.T) {
	previous := encoding.GetCodec(encoding.Name)
	t.Cleanup(func() { encoding.RegisterCodecV2(previous) })
	boom := errors.New("marshal")
	encoding.RegisterCodecV1(failingEncoding{err: boom})
	recorder := &recordingSender{}
	s := sender{Options: DefaultOptions(), Sender: recorder}
	if err := s.send(&api.EchoRequest{}, &CallOptions{EncodingName: encoding.Name}); !errors.Is(err, boom) {
		t.Errorf("send error = %v, want the header marshal failure", err)
	}
	if len(recorder.sentCalls()) != 0 {
		t.Error("send wrote frames for a header it could not encode")
	}
}
