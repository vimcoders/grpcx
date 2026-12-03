package transport

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

// TestCallOptionsApplyOverridesNonZeroFields covers the merge rule for every
// header field: a non-zero value replaces the earlier one, a zero leaves it.
func TestCallOptionsApplyOverridesNonZeroFields(t *testing.T) {
	dest := api.CallOptions{
		Timeout:        10,
		FullMethodName: "/old",
		Service:        "old",
		Code:           3,
		Desc:           "old",
		Metadatas:      []string{"a", "1"},
		StreamID:       7,
		EncodingName:   "old",
	}
	opt := CallOptions{
		Timeout:        20,
		FullMethodName: "/new",
		Service:        "new",
		Code:           4,
		Desc:           "new",
		Metadatas:      []string{"b", "2"},
		StreamID:       9,
		EncodingName:   "new",
	}
	opt.apply(&dest)

	if dest.Timeout != 20 || dest.FullMethodName != "/new" || dest.Service != "new" {
		t.Errorf("header = %+v, want the option's timeout, method and service", &dest)
	}
	if dest.Code != 4 || dest.Desc != "new" || dest.EncodingName != "new" {
		t.Errorf("header = %+v, want the option's code, desc and encoding", &dest)
	}
	if got, want := dest.Metadatas, []string{"a", "1", "b", "2"}; !slices.Equal(got, want) {
		t.Errorf("Metadatas = %v, want %v appended in order", got, want)
	}
	if dest.StreamID != 7 {
		t.Errorf("StreamID = %d, want the existing 7", dest.StreamID)
	}

	empty := api.CallOptions{
		Timeout:        20,
		FullMethodName: "/keep",
		Service:        "keep",
		Code:           4,
		Desc:           "keep",
		Metadatas:      []string{"a", "1"},
		StreamID:       7,
		EncodingName:   "keep",
	}
	zero := CallOptions{}
	zero.apply(&empty)
	if empty.Timeout != 20 || empty.FullMethodName != "/keep" || empty.Service != "keep" ||
		empty.Code != 4 || empty.Desc != "keep" || empty.StreamID != 7 || empty.EncodingName != "keep" {
		t.Errorf("header = %+v, want every field left alone", &empty)
	}
}

// TestCallOptionsApplyFillsAnEmptyStreamID covers the reversed field: an option
// only claims the id while the header has none.
func TestCallOptionsApplyFillsAnEmptyStreamID(t *testing.T) {
	var dest api.CallOptions
	opt := CallOptions{StreamID: 11}
	opt.apply(&dest)
	if dest.StreamID != 11 {
		t.Errorf("StreamID = %d, want 11", dest.StreamID)
	}
}

// TestMergeCallOptionsFollowsTheOrder covers the list form: later non-zero
// options win, accumulating metadata and filling only an empty stream id.
func TestMergeCallOptionsFollowsTheOrder(t *testing.T) {
	var dest api.CallOptions
	MergeCallOptions(&dest,
		&CallOptions{FullMethodName: "/first", Metadatas: []string{"a", "1"}, StreamID: 3},
		&CallOptions{FullMethodName: "/second", Metadatas: []string{"b", "2"}, StreamID: 4},
	)
	if dest.FullMethodName != "/second" {
		t.Errorf("FullMethodName = %q, want /second", dest.FullMethodName)
	}
	if dest.StreamID != 3 {
		t.Errorf("StreamID = %d, want the first 3", dest.StreamID)
	}
	if got, want := dest.Metadatas, []string{"a", "1", "b", "2"}; !slices.Equal(got, want) {
		t.Errorf("Metadatas = %v, want %v", got, want)
	}
}

// TestWithCallOptionsCopiesEveryField covers the adapter that turns a decoded
// header back into an option: nothing is dropped, encoding included.
func TestWithCallOptionsCopiesEveryField(t *testing.T) {
	in := &api.CallOptions{
		Timeout:        12,
		FullMethodName: "/api.EchoService/Echo",
		Service:        "api.EchoService",
		Code:           5,
		Desc:           "desc",
		Metadatas:      []string{"k", "v"},
		StreamID:       21,
		EncodingName:   encoding.Name,
	}
	var out api.CallOptions
	WithCallOptions(in).apply(&out)
	if out.Timeout != in.Timeout || out.FullMethodName != in.FullMethodName || out.Service != in.Service ||
		out.Code != in.Code || out.Desc != in.Desc || out.StreamID != in.StreamID || out.EncodingName != in.EncodingName {
		t.Errorf("copied header = %+v, want %+v", &out, in)
	}
	if len(out.Metadatas) != 2 || out.Metadatas[0] != "k" || out.Metadatas[1] != "v" {
		t.Errorf("Metadatas = %v, want k/v", out.Metadatas)
	}
}

// TestWithMaxStreamsFallsBackToTheDefault covers the zero rule.
func TestWithMaxStreamsFallsBackToTheDefault(t *testing.T) {
	opt := DefaultOptions()
	WithMaxStreams(0)(&opt)
	if got := opt.maxStreams; got != uint32(defaultMaxStreams) {
		t.Errorf("maxStreams = %d, want %d", got, defaultMaxStreams)
	}
	WithMaxStreams(9)(&opt)
	if got := opt.maxStreams; got != 9 {
		t.Errorf("maxStreams = %d, want 9", got)
	}
}

// TestTimeoutOptionsFallBackToTheirDefaults covers the four duration options.
func TestTimeoutOptionsFallBackToTheirDefaults(t *testing.T) {
	opt := DefaultOptions()
	WithTimeout(0)(&opt)
	WithReadTimeout(0)(&opt)
	WithWriteTimeout(0)(&opt)
	if opt.timeout != defaultTimeout {
		t.Errorf("timeout = %s, want %s", opt.timeout, defaultTimeout)
	}
	if opt.readTimeout != defaultReadTimeout {
		t.Errorf("readTimeout = %s, want %s", opt.readTimeout, defaultReadTimeout)
	}
	if opt.writeTimeout != defaultWriteTimeout {
		t.Errorf("writeTimeout = %s, want %s", opt.writeTimeout, defaultWriteTimeout)
	}

	WithTimeout(time.Millisecond)(&opt)
	WithReadTimeout(2 * time.Millisecond)(&opt)
	WithWriteTimeout(3 * time.Millisecond)(&opt)
	if opt.timeout != time.Millisecond || opt.readTimeout != 2*time.Millisecond || opt.writeTimeout != 3*time.Millisecond {
		t.Errorf("timeouts = (%s, %s, %s), want the configured values", opt.timeout, opt.readTimeout, opt.writeTimeout)
	}
}

// TestDefaultOptionsAndAccessors covers the starting configuration and the two
// accessors.
func TestDefaultOptionsAndAccessors(t *testing.T) {
	opt := DefaultOptions()
	if got := opt.Timeout(); got != defaultTimeout {
		t.Errorf("Timeout = %s, want %s", got, defaultTimeout)
	}
	if got := opt.Keepalive(); got != defaultKeepalive {
		t.Errorf("Keepalive = %s, want %s", got, defaultKeepalive)
	}
	if opt.maxStreams != uint32(defaultMaxStreams) {
		t.Errorf("maxStreams = %d, want %d", opt.maxStreams, defaultMaxStreams)
	}
	if opt.readTimeout != defaultReadTimeout || opt.writeTimeout != defaultWriteTimeout {
		t.Errorf("timeouts = (%s, %s), want the defaults", opt.readTimeout, opt.writeTimeout)
	}
}

// TestRegisterCodecWrapsAndLookupIsFirstMatch covers the registry: entries are
// wrapped, lookups are case-sensitive, and a duplicate name resolves to the
// entry registered first.
func TestRegisterCodecWrapsAndLookupIsFirstMatch(t *testing.T) {
	opt := DefaultOptions()
	first := stubEncodingCodec{name: "custom", marshal: func(any) ([]byte, error) { return []byte("first"), nil }}
	second := stubEncodingCodec{name: "custom", marshal: func(any) ([]byte, error) { return []byte("second"), nil }}
	opt.RegisterCodec(first)
	opt.RegisterCodec(second)

	if _, err := opt.GetCodec(encoding.Name); status.Code(err) != codes.Unimplemented {
		t.Errorf("built-in lookup code = %v, want Unimplemented before it is appended", status.Code(err))
	}

	codec, err := opt.GetCodec("custom")
	if err != nil {
		t.Fatalf("GetCodec(custom): %v", err)
	}
	if _, ok := codec.(*emptyCodec); !ok {
		t.Errorf("registered entry is %T, want *emptyCodec", codec)
	}
	buf, err := codec.Marshal("x")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if got := string(buf.ReadOnlyData()); got != "first" {
		t.Errorf("Marshal = %q, want the first entry's first", got)
	}
	buf.Free()

	if _, err := opt.GetCodec("Custom"); status.Code(err) != codes.Unimplemented {
		t.Errorf("case-mismatched lookup code = %v, want Unimplemented", status.Code(err))
	}
}

// TestWithCodecAppendsToTheRegistry covers the Option form.
func TestWithCodecAppendsToTheRegistry(t *testing.T) {
	opt := DefaultOptions()
	WithCodec(stubEncodingCodec{name: "via-option"})(&opt)
	if _, err := opt.GetCodec("via-option"); err != nil {
		t.Errorf("GetCodec: %v", err)
	}
}

// TestDecodeCallOptionsReadsTheHeaderFrame covers a well-formed header, the
// malformed one and a read failure; the frame is freed in every case.
func TestDecodeCallOptionsReadsTheHeaderFrame(t *testing.T) {
	codec := &defaultCodec{}
	header := api.CallOptions{FullMethodName: "/m", StreamID: 5}
	frame := &trackedBuffer{data: marshalProto(t, &header)}
	recv := &sliceRecver{bufs: []Buffer{frame}}

	opt, err := decodeCallOptions(recv, codec)
	if err != nil {
		t.Fatalf("decodeCallOptions: %v", err)
	}
	if opt.FullMethodName != "/m" || opt.StreamID != 5 {
		t.Errorf("header = %+v, want /m on stream 5", opt)
	}
	if !frame.freed {
		t.Error("the header frame was not freed")
	}

	bad := &trackedBuffer{data: []byte{0xff, 0xff, 0xff}}
	if _, err := decodeCallOptions(&sliceRecver{bufs: []Buffer{bad}}, codec); status.Code(err) != codes.InvalidArgument {
		t.Errorf("malformed header code = %v, want InvalidArgument", status.Code(err))
	}
	if !bad.freed {
		t.Error("the malformed frame was not freed")
	}

	readErr := errors.New("read failed")
	if _, err := decodeCallOptions(&sliceRecver{err: readErr}, codec); !errors.Is(err, readErr) {
		t.Errorf("err = %v, want %v", err, readErr)
	}
}

// TestSenderWritesHeaderThenBody covers the two-frame send: the header names the
// stream and subtype, the body is the encoded message.
func TestSenderWritesHeaderThenBody(t *testing.T) {
	out := &recordSender{}
	s := sender{Options: withBuiltinCodec(), Sender: out}
	req := &api.EchoRequest{Message: "payload"}

	opt := &CallOptions{FullMethodName: "/m", StreamID: 6, EncodingName: encoding.Name}
	if err := s.send(req, opt); err != nil {
		t.Fatalf("send: %v", err)
	}
	if len(out.frames) != 2 {
		t.Fatalf("sent %d frames, want 2", len(out.frames))
	}
	header := headerFrame(t, out.frames[0])
	if header.FullMethodName != "/m" || header.StreamID != 6 || header.EncodingName != encoding.Name {
		t.Errorf("header = %+v, want /m on stream 6 in proto", header)
	}
	var decoded api.EchoRequest
	if err := decodeProtoFrame(t, out.frames[1], &decoded); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if decoded.Message != "payload" {
		t.Errorf("body message = %q, want payload", decoded.Message)
	}
}

// TestSenderRefusesAnUnknownBodySubtype covers the body lookup: the header still
// has to resolve, but the payload is refused before anything is written.
func TestSenderRefusesAnUnknownBodySubtype(t *testing.T) {
	out := &recordSender{}
	s := sender{Options: withBuiltinCodec(), Sender: out}

	err := s.send(&api.EchoRequest{Message: "x"}, &CallOptions{StreamID: 1, EncodingName: "json"})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
	if len(out.frames) != 0 {
		t.Errorf("sent %d frames, want none", len(out.frames))
	}
}

// TestSenderRefusesAMissingHeaderCodec covers the registry without the built-in
// entry: the header cannot be encoded, so nothing is written.
func TestSenderRefusesAMissingHeaderCodec(t *testing.T) {
	out := &recordSender{}
	s := sender{Options: DefaultOptions(), Sender: out}

	err := s.send(&api.EchoRequest{Message: "x"}, &CallOptions{StreamID: 1, EncodingName: encoding.Name})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
	if len(out.frames) != 0 {
		t.Errorf("sent %d frames, want none", len(out.frames))
	}
}

// TestSenderRefusesANonProtoBody covers the body codec's own refusal.
func TestSenderRefusesANonProtoBody(t *testing.T) {
	out := &recordSender{}
	s := sender{Options: withBuiltinCodec(), Sender: out}

	err := s.send("not a message", &CallOptions{StreamID: 1, EncodingName: encoding.Name})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
	if len(out.frames) != 0 {
		t.Errorf("sent %d frames, want none", len(out.frames))
	}
}

// TestSenderRefusesAFailingHeaderCodec covers a registry entry under
// encoding.Name that cannot encode api.CallOptions: nothing is written.
func TestSenderRefusesAFailingHeaderCodec(t *testing.T) {
	boom := errors.New("header encode failed")
	opt := DefaultOptions()
	WithCodec(stubEncodingCodec{name: encoding.Name, marshal: func(any) ([]byte, error) { return nil, boom }})(&opt)
	out := &recordSender{}
	s := sender{Options: opt, Sender: out}

	err := s.send(&api.EchoRequest{Message: "x"}, &CallOptions{StreamID: 1, EncodingName: encoding.Name})
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
	if len(out.frames) != 0 {
		t.Errorf("sent %d frames, want none", len(out.frames))
	}
}

// TestSenderRefusesAFailingBodyCodec covers a body codec that fails after the
// header encoded: the error comes back and the header frame is freed.
func TestSenderRefusesAFailingBodyCodec(t *testing.T) {
	boom := errors.New("body encode failed")
	opt := withBuiltinCodec()
	WithCodec(stubEncodingCodec{name: "bad", marshal: func(any) ([]byte, error) { return nil, boom }})(&opt)
	out := &recordSender{}
	s := sender{Options: opt, Sender: out}

	err := s.send(&api.EchoRequest{Message: "x"}, &CallOptions{StreamID: 1, EncodingName: "bad"})
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
	if len(out.frames) != 0 {
		t.Errorf("sent %d frames, want none", len(out.frames))
	}
}

// TestSenderPropagatesTheSendError covers the connection failure.
func TestSenderPropagatesTheSendError(t *testing.T) {
	boom := errors.New("write failed")
	s := sender{Options: withBuiltinCodec(), Sender: &recordSender{err: boom}}
	err := s.send(&api.EchoRequest{Message: "x"}, &CallOptions{StreamID: 1, EncodingName: encoding.Name})
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}
