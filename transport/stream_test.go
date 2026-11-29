package transport

import (
	"context"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// TestCallOptionsApplyOverridesTheNonZeroFields covers the merge rule: each
// non-zero field replaces what an earlier option put there, and Metadatas
// accumulates instead of replacing.
func TestCallOptionsApplyOverridesTheNonZeroFields(t *testing.T) {
	out := api.CallOptions{
		Timeout:        5,
		FullMethodName: "/old",
		Service:        "old",
		Code:           1,
		Desc:           "old",
		Metadatas:      []string{"a", "1"},
		StreamID:       9,
		EncodingName:   "old",
	}
	c := CallOptions{
		Timeout:        7,
		FullMethodName: "/new",
		Service:        "new",
		Code:           2,
		Desc:           "new",
		Metadatas:      []string{"b", "2"},
		StreamID:       9,
		EncodingName:   "new",
	}
	c.apply(&out)
	if out.Timeout != 7 || out.FullMethodName != "/new" || out.Service != "new" {
		t.Errorf("header = %+v, want the option's timeout, method and service", &out)
	}
	if out.Code != 2 || out.Desc != "new" || out.EncodingName != "new" {
		t.Errorf("header = %+v, want the option's code, desc and subtype", &out)
	}
	if len(out.Metadatas) != 4 || out.Metadatas[0] != "a" || out.Metadatas[2] != "b" {
		t.Errorf("Metadatas = %v, want the header's pairs kept and the option's appended", out.Metadatas)
	}
}

// TestCallOptionsApplyLeavesZeroFieldsAlone covers the other half: an option that
// names nothing does not erase what the header already carries, so "this header
// named no timeout" survives to the call site.
func TestCallOptionsApplyLeavesZeroFieldsAlone(t *testing.T) {
	var out api.CallOptions
	out.Timeout = 5
	out.FullMethodName = "/kept"
	out.Service = "kept"
	out.Code = 1
	out.Desc = "kept"
	out.StreamID = 3
	out.EncodingName = "kept"
	(&CallOptions{}).apply(&out)
	if out.Timeout != 5 || out.FullMethodName != "/kept" || out.Service != "kept" {
		t.Errorf("header = %+v, want the header untouched by a zero option", &out)
	}
	if out.Code != 1 || out.Desc != "kept" || out.StreamID != 3 || out.EncodingName != "kept" {
		t.Errorf("header = %+v, want the status, id and subtype untouched", &out)
	}
}

// TestCallOptionsApplyCannotMoveAFrameOntoAnotherStream covers the one field that
// runs the other way: a header that already carries an id keeps it, and an option
// only fills an empty one.
func TestCallOptionsApplyCannotMoveAFrameOntoAnotherStream(t *testing.T) {
	out := api.CallOptions{StreamID: 7}
	(&CallOptions{StreamID: 99}).apply(&out)
	if out.StreamID != 7 {
		t.Errorf("StreamID = %d, want 7: the header keeps its own id", out.StreamID)
	}
	empty := api.CallOptions{}
	(&CallOptions{StreamID: 99}).apply(&empty)
	if empty.StreamID != 99 {
		t.Errorf("StreamID = %d, want 99: an option fills an empty id", empty.StreamID)
	}
}

// TestWithCallOptionsCopiesEveryField covers the adapter the dispatcher uses: the
// handler sees the same call the header carried, subtype included.
func TestWithCallOptionsCopiesEveryField(t *testing.T) {
	readonly := &api.CallOptions{
		Service:        "svc",
		FullMethodName: "/svc/M",
		Timeout:        5,
		Metadatas:      []string{"k", "v"},
		Code:           3,
		Desc:           "d",
		StreamID:       11,
		EncodingName:   "custom",
	}
	var out api.CallOptions
	WithCallOptions(readonly).apply(&out)
	if out.Service != "svc" || out.FullMethodName != "/svc/M" || out.Timeout != 5 {
		t.Errorf("header = %+v, want every field copied", &out)
	}
	if out.Code != 3 || out.Desc != "d" || out.StreamID != 11 || out.EncodingName != "custom" {
		t.Errorf("header = %+v, want the status, id and subtype copied", &out)
	}
	if len(out.Metadatas) != 2 || out.Metadatas[0] != "k" {
		t.Errorf("Metadatas = %v, want the pairs copied", out.Metadatas)
	}
}

// TestDecodeCallOptionsReturnsTheHeaderAndFreesTheFrame covers the decode helper:
// the header comes back as the wire carried it, and the frame goes back to the
// pool because the decoder owns it once Recv returned.
func TestDecodeCallOptionsReturnsTheHeaderAndFreesTheFrame(t *testing.T) {
	b := headerPayload(t, &api.CallOptions{StreamID: 4, FullMethodName: "/svc/M", EncodingName: "custom"})
	recv := &scriptedRecver{frames: []Buffer{b}}
	h, err := decodeCallOptions(recv, &defaultCodec{})
	if err != nil {
		t.Fatalf("decodeCallOptions: %v", err)
	}
	if h.StreamID != 4 || h.FullMethodName != "/svc/M" || h.EncodingName != "custom" {
		t.Errorf("header = %+v, want the decoded fields", h)
	}
	if b.(*countedBuffer).frees != 1 {
		t.Errorf("frame freed %d times, want 1", b.(*countedBuffer).frees)
	}
}

// TestDecodeCallOptionsReportsAReadError covers a connection that breaks before
// the header frame arrives: nothing is decoded and nothing is freed.
func TestDecodeCallOptionsReportsAReadError(t *testing.T) {
	recv := &scriptedRecver{err: status.Unavailable.Err()}
	if _, err := decodeCallOptions(recv, &defaultCodec{}); statusCode(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable (err = %v)", statusCode(err), err)
	}
}

// TestDecodeCallOptionsReportsADecodeError covers a header frame the codec cannot
// read: the error comes back as the codec reported it, and the frame is freed
// anyway.
func TestDecodeCallOptionsReportsADecodeError(t *testing.T) {
	b := newCountedBuffer([]byte{0xff})
	recv := &scriptedRecver{frames: []Buffer{b}}
	if _, err := decodeCallOptions(recv, &fixedCodec{name: "custom", err: status.Internal.Err()}); statusCode(err) != codes.Internal {
		t.Errorf("code = %v, want Internal (err = %v)", statusCode(err), err)
	}
	if b.frees != 1 {
		t.Errorf("frame freed %d times, want 1", b.frees)
	}
}

// TestHandleRunsTheHandlerAndReturnsItsReply covers the success path: the payload
// is decoded through the header's subtype, the handler runs, and the reply goes
// back to the dispatcher while the payload stays the caller's.
func TestHandleRunsTheHandlerAndReturnsItsReply(t *testing.T) {
	payload := protoPayload(t, &api.EchoRequest{Message: "hi"})
	d := &defaultMethodHandler{Options: *builtInOptions(), Handler: echoHandler}
	reply, err := d.Handle(context.Background(), payload, WithCallOptions(&api.CallOptions{StreamID: 5}))
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	resp, ok := reply.(*api.EchoResponse)
	if !ok || resp.Message != "hi!" {
		t.Errorf("reply = %v, want the handler's EchoResponse", reply)
	}
	if payload.(*countedBuffer).frees != 0 {
		t.Errorf("payload freed %d times, want 0: the caller owns it", payload.(*countedBuffer).frees)
	}
}

// TestHandleUsesTheServerTimeoutWhenTheHeaderNamesNone covers the fallback chain:
// the header's timeout, then WithServerTimeout, then defaultTimeout.
func TestHandleUsesTheServerTimeoutWhenTheHeaderNamesNone(t *testing.T) {
	o := builtInOptions()
	o.timeout = 200 * time.Millisecond
	d := &defaultMethodHandler{
		Options: *o,
		Handler: func(_ any, ctx context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Error("handler context carries no deadline")
				return &api.Empty{}, nil
			}
			if left := time.Until(dl); left > 250*time.Millisecond {
				t.Errorf("deadline is %v away, want the server timeout of 200ms", left)
			}
			return &api.Empty{}, nil
		},
	}
	if _, err := d.Handle(context.Background(), newCountedBuffer(nil), WithCallOptions(&api.CallOptions{})); err != nil {
		t.Fatalf("Handle: %v", err)
	}
}

// TestHandleLetsTheHeaderTimeoutWinOverTheServerTimeout covers the precedence: a
// header that names a timeout wins, so a caller can cut a call short.
func TestHandleLetsTheHeaderTimeoutWinOverTheServerTimeout(t *testing.T) {
	o := builtInOptions()
	o.timeout = time.Second
	d := &defaultMethodHandler{
		Options: *o,
		Handler: func(_ any, ctx context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Error("handler context carries no deadline")
				return &api.Empty{}, nil
			}
			if left := time.Until(dl); left > 100*time.Millisecond {
				t.Errorf("deadline is %v away, want the header's 10ms", left)
			}
			return &api.Empty{}, nil
		},
	}
	if _, err := d.Handle(context.Background(), newCountedBuffer(nil), WithCallOptions(&api.CallOptions{Timeout: 10})); err != nil {
		t.Fatalf("Handle: %v", err)
	}
}

// TestHandleCapsTheDeadlineAtTheDefaultTimeout covers the ceiling: a header naming
// ten seconds still gives the handler one second.
func TestHandleCapsTheDeadlineAtTheDefaultTimeout(t *testing.T) {
	d := &defaultMethodHandler{
		Options: *builtInOptions(),
		Handler: func(_ any, ctx context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Error("handler context carries no deadline")
				return &api.Empty{}, nil
			}
			if left := time.Until(dl); left > defaultTimeout+100*time.Millisecond {
				t.Errorf("deadline is %v away, want the %v ceiling", left, defaultTimeout)
			}
			return &api.Empty{}, nil
		},
	}
	if _, err := d.Handle(context.Background(), newCountedBuffer(nil), WithCallOptions(&api.CallOptions{Timeout: 10_000})); err != nil {
		t.Fatalf("Handle: %v", err)
	}
}

// TestHandleFallsBackToTheBuiltInSubtype covers a header that names no subtype:
// the payload is decoded through the built-in entry, the same fallback sender.send
// applies to the reply.
func TestHandleFallsBackToTheBuiltInSubtype(t *testing.T) {
	d := &defaultMethodHandler{Options: *builtInOptions(), Handler: echoHandler}
	payload := protoPayload(t, &api.EchoRequest{Message: "hi"})
	reply, err := d.Handle(context.Background(), payload, WithCallOptions(&api.CallOptions{}))
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := reply.(*api.EchoResponse).Message; got != "hi!" {
		t.Errorf("reply = %q, want hi!", got)
	}
}

// TestHandleResolvesTheCodecFromTheHeaderSubtype covers the registry lookup: a
// header naming a registered entry decodes the payload through it, not through
// the built-in protobuf code.
func TestHandleResolvesTheCodecFromTheHeaderSubtype(t *testing.T) {
	o := builtInOptions()
	inner := &byteCodec{name: "custom"}
	o.RegisterCodec(inner)
	handlerRan := false
	d := &defaultMethodHandler{
		Options: *o,
		Handler: func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			handlerRan = true
			return &api.EchoResponse{Message: "custom"}, nil
		},
	}
	reply, err := d.Handle(context.Background(), newCountedBuffer([]byte{0x01}), WithCallOptions(&api.CallOptions{EncodingName: "custom"}))
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if !handlerRan {
		t.Fatal("handler did not run")
	}
	if got := reply.(*api.EchoResponse).Message; got != "custom" {
		t.Errorf("reply = %q, want custom", got)
	}
	if len(inner.marshaled) != 0 {
		t.Errorf("embedded codec recorded %d marshals, want 0: only Unmarshal runs here", len(inner.marshaled))
	}
}

// TestHandleRefusesAnUnknownSubtypeBeforeDecoding covers a header naming a
// subtype this side does not have: the lookup error is returned and the handler
// never runs, so a payload in an unknown format is not decoded by mistake.
func TestHandleRefusesAnUnknownSubtypeBeforeDecoding(t *testing.T) {
	handlerRan := false
	d := &defaultMethodHandler{
		Options: *builtInOptions(),
		Handler: func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			handlerRan = true
			return &api.Empty{}, nil
		},
	}
	payload := newCountedBuffer([]byte{0x01})
	_, err := d.Handle(context.Background(), payload, WithCallOptions(&api.CallOptions{EncodingName: "nope"}))
	if statusCode(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
	if handlerRan {
		t.Error("handler ran for an unknown subtype")
	}
	if payload.frees != 0 {
		t.Errorf("payload freed %d times, want 0: Handle never frees it", payload.frees)
	}
}

// TestHandleReportsDeadlineExceededForAHandlerThatRanPastItsContext covers the
// guard on the success path: a handler that finished after its deadline is not
// allowed to claim success.
func TestHandleReportsDeadlineExceededForAHandlerThatRanPastItsContext(t *testing.T) {
	d := &defaultMethodHandler{
		Options: *builtInOptions(),
		Handler: func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			time.Sleep(60 * time.Millisecond)
			return &api.EchoResponse{Message: "late"}, nil
		},
	}
	_, err := d.Handle(context.Background(), newCountedBuffer(nil), WithCallOptions(&api.CallOptions{Timeout: 20}))
	if statusCode(err) != codes.DeadlineExceeded {
		t.Errorf("code = %v, want DeadlineExceeded (err = %v)", statusCode(err), err)
	}
}

// TestHandleKeepsTheHandlerErrorForAHandlerThatRanPastItsContext pins the current
// behaviour on the error path: the deadline check runs only after a success, so a
// handler that failed late reports its own code rather than DeadlineExceeded. The
// caller cannot tell a slow failure from a fast one.
func TestHandleKeepsTheHandlerErrorForAHandlerThatRanPastItsContext(t *testing.T) {
	d := &defaultMethodHandler{
		Options: *builtInOptions(),
		Handler: func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			time.Sleep(60 * time.Millisecond)
			return nil, status.Error(codes.FailedPrecondition, "late")
		},
	}
	_, err := d.Handle(context.Background(), newCountedBuffer(nil), WithCallOptions(&api.CallOptions{Timeout: 20}))
	if statusCode(err) != codes.FailedPrecondition {
		t.Errorf("code = %v, want the handler's FailedPrecondition (err = %v)", statusCode(err), err)
	}
	if got := status.Convert(err).Message(); got != "late" {
		t.Errorf("message = %q, want the handler's own description", got)
	}
}

// TestHandleRejectsMalformedMetadata covers the metadata guard: an odd pair count
// fails the call with InvalidArgument instead of decoding a half-built request.
func TestHandleRejectsMalformedMetadata(t *testing.T) {
	d := &defaultMethodHandler{Options: *builtInOptions(), Handler: echoHandler}
	_, err := d.Handle(context.Background(), newCountedBuffer(nil), WithCallOptions(&api.CallOptions{Metadatas: []string{"k"}}))
	if statusCode(err) != codes.InvalidArgument {
		t.Errorf("code = %v, want InvalidArgument (err = %v)", statusCode(err), err)
	}
}

// TestHandleRecoversAPanic covers the recover: a panicking handler becomes
// Internal with the panic value in the description, and the connection survives.
func TestHandleRecoversAPanic(t *testing.T) {
	d := &defaultMethodHandler{
		Options: *builtInOptions(),
		Handler: func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			panic("boom")
		},
	}
	reply, err := d.Handle(context.Background(), newCountedBuffer(nil), WithCallOptions(&api.CallOptions{}))
	if statusCode(err) != codes.Internal {
		t.Fatalf("code = %v, want Internal (err = %v)", statusCode(err), err)
	}
	if reply != nil {
		t.Errorf("reply = %v, want nil", reply)
	}
	if got := status.Convert(err).Message(); got != "recover: boom" {
		t.Errorf("message = %q, want recover: boom", got)
	}
}

// TestSenderSendWritesTheHeaderThenTheBody covers the reply encoding: the header
// announces the stream and the subtype the request named, and the body is encoded
// by the entry that subtype selects.
func TestSenderSendWritesTheHeaderThenTheBody(t *testing.T) {
	snd := &recordingSender{}
	o := builtInOptions()
	inner := &byteCodec{name: "custom", marshal: []byte{0x02}}
	o.RegisterCodec(inner)
	s := &sender{Options: *o, Sender: snd}
	if err := s.send(&api.EchoResponse{Message: "hi"}, WithCallOptions(&api.CallOptions{StreamID: 6, EncodingName: "custom"})); err != nil {
		t.Fatalf("send: %v", err)
	}
	if len(snd.frames()) != 1 || len(snd.frames()[0]) != 2 {
		t.Fatalf("Send calls = %d, want one call with two frames", len(snd.frames()))
	}
	h := decodeHeader(t, snd.frames()[0][0])
	if h.StreamID != 6 || h.EncodingName != "custom" {
		t.Errorf("header = %+v, want the request's id and subtype", h)
	}
	if got := snd.frames()[0][1]; len(got) != 1 || got[0] != 0x02 {
		t.Errorf("body = %x, want the custom codec's bytes", got)
	}
}

// TestSenderSendRejectsAnUnnamedSubtypeBeforeWriting pins the sender contract:
// unlike the server interceptor, send does not default an empty subtype, so the
// body codec lookup fails before either frame is written.
func TestSenderSendRejectsAnUnnamedSubtypeBeforeWriting(t *testing.T) {
	snd := &recordingSender{}
	s := &sender{Options: *builtInOptions(), Sender: snd}
	err := s.send(&api.EchoResponse{Message: "hi"}, WithCallOptions(&api.CallOptions{StreamID: 6}))
	if statusCode(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
	if len(snd.frames()) != 0 {
		t.Errorf("Send was called %d times, want 0", len(snd.frames()))
	}
}

// TestSenderSendRejectsAnUnknownSubtypeBeforeWriting covers the guard: a subtype
// the registry does not hold fails the reply before a single frame is written.
func TestSenderSendRejectsAnUnknownSubtypeBeforeWriting(t *testing.T) {
	snd := &recordingSender{}
	s := &sender{Options: *builtInOptions(), Sender: snd}
	err := s.send(&api.EchoResponse{Message: "hi"}, WithCallOptions(&api.CallOptions{StreamID: 6, EncodingName: "nope"}))
	if statusCode(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
	if len(snd.frames()) != 0 {
		t.Errorf("Send was called %d times, want 0", len(snd.frames()))
	}
}

// TestSenderSendRefusesWithoutABuiltInCodec covers a registry with no entry under
// encoding.Name: the reply header cannot be encoded at all, so send fails before
// it looks at the body.
func TestSenderSendRefusesWithoutABuiltInCodec(t *testing.T) {
	snd := &recordingSender{}
	s := &sender{Options: DefaultOptions(), Sender: snd}
	if err := s.send(&api.Empty{}, WithCallOptions(&api.CallOptions{StreamID: 1})); statusCode(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
	if len(snd.frames()) != 0 {
		t.Errorf("Send was called %d times, want 0", len(snd.frames()))
	}
}

// TestSenderSendReportsAHeaderMarshalError covers the header frame failing to
// encode: no frame reaches the connection, and the error is the codec's.
func TestSenderSendReportsAHeaderMarshalError(t *testing.T) {
	snd := &recordingSender{}
	o := DefaultOptions()
	o.RegisterCodec(&byteCodec{name: encoding.Name, err: status.Internal.Err()})
	s := &sender{Options: o, Sender: snd}
	opts := WithCallOptions(&api.CallOptions{StreamID: 1, EncodingName: encoding.Name})
	if err := s.send(&api.Empty{}, opts); statusCode(err) != codes.Internal {
		t.Errorf("code = %v, want Internal (err = %v)", statusCode(err), err)
	}
	if len(snd.frames()) != 0 {
		t.Errorf("Send was called %d times, want 0", len(snd.frames()))
	}
}

// TestSenderSendReportsABodyMarshalError covers the body frame failing to encode:
// the header is not written either, because the pair is written in one call.
func TestSenderSendReportsABodyMarshalError(t *testing.T) {
	snd := &recordingSender{}
	o := builtInOptions()
	o.RegisterCodec(&byteCodec{name: "custom", err: status.Internal.Err()})
	s := &sender{Options: *o, Sender: snd}
	err := s.send(&api.EchoResponse{Message: "hi"}, WithCallOptions(&api.CallOptions{StreamID: 1, EncodingName: "custom"}))
	if statusCode(err) != codes.Internal {
		t.Errorf("code = %v, want Internal (err = %v)", statusCode(err), err)
	}
	if len(snd.frames()) != 0 {
		t.Errorf("Send was called %d times, want 0", len(snd.frames()))
	}
}

// TestSenderSendPropagatesAWriteError covers the transport surfacing its own
// failure: the frame never landed, so the call fails with what Send reported.
func TestSenderSendPropagatesAWriteError(t *testing.T) {
	snd := &recordingSender{err: status.Unavailable.Err()}
	s := &sender{Options: *builtInOptions(), Sender: snd}
	opts := WithCallOptions(&api.CallOptions{StreamID: 1, EncodingName: encoding.Name})
	if err := s.send(&api.EchoResponse{Message: "hi"}, opts); statusCode(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable (err = %v)", statusCode(err), err)
	}
}

// TestClientStreamHandleHandsTheReplyToTheSlot covers the routing path: the
// payload lands in the receive slot tagged with the options the dispatcher
// decoded, and it stays unfreed for the caller.
func TestClientStreamHandleHandsTheReplyToTheSlot(t *testing.T) {
	s, cancel := newClientStream(3)
	defer cancel()
	b := newCountedBuffer([]byte{0x01})
	if err := s.Handle(context.Background(), b, WithCallOptions(&api.CallOptions{StreamID: 3, Code: uint32(codes.OK)})); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	reply, err := s.recv()
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if reply.Buffer != b {
		t.Error("the slot holds another buffer")
	}
	if b.frees != 0 {
		t.Errorf("payload freed %d times, want 0: the caller now owns it", b.frees)
	}
	var out api.CallOptions
	for _, v := range reply.CallOptions {
		v.apply(&out)
	}
	if out.StreamID != 3 || codes.Code(out.Code) != codes.OK {
		t.Errorf("options = %+v, want the dispatcher's stream and code", &out)
	}
}

// TestClientStreamHandleDropsAPayloadForAClosedStream covers a reply that arrives
// after the call ended: it goes back to the pool instead of sitting in a slot
// nobody reads.
func TestClientStreamHandleDropsAPayloadForAClosedStream(t *testing.T) {
	s, cancel := newClientStream(4)
	cancel()
	b := newCountedBuffer([]byte{0x01})
	if err := s.Handle(context.Background(), b, WithCallOptions(&api.CallOptions{StreamID: 4})); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if b.frees != 1 {
		t.Errorf("payload freed %d times, want 1", b.frees)
	}
}

// TestClientStreamHandleDropsAPayloadForAnOccupiedSlot covers the second reply on
// the same stream: the slot holds one, so the extra frame is freed rather than
// blocking the receive loop.
func TestClientStreamHandleDropsAPayloadForAnOccupiedSlot(t *testing.T) {
	s, cancel := newClientStream(5)
	defer cancel()
	first := newCountedBuffer([]byte{0x01})
	if err := s.Handle(context.Background(), first, WithCallOptions(&api.CallOptions{StreamID: 5})); err != nil {
		t.Fatalf("first Handle: %v", err)
	}
	second := newCountedBuffer([]byte{0x02})
	if err := s.Handle(context.Background(), second, WithCallOptions(&api.CallOptions{StreamID: 5})); err != nil {
		t.Fatalf("second Handle: %v", err)
	}
	if second.frees != 1 {
		t.Errorf("second payload freed %d times, want 1", second.frees)
	}
	if first.frees != 0 {
		t.Errorf("first payload freed %d times, want 0: it is still in the slot", first.frees)
	}
}

// TestClientStreamRecvReportsCanceledAndUnavailable covers the two ways a call
// ends before a reply: a canceled context reports Canceled, an expired deadline
// reports Unavailable, because the stream cannot tell which deadline fired.
func TestClientStreamRecvReportsCanceledAndUnavailable(t *testing.T) {
	s, cancel := newClientStream(6)
	cancel()
	if _, err := s.recv(); statusCode(err) != codes.Canceled {
		t.Errorf("canceled: code = %v, want Canceled (err = %v)", statusCode(err), err)
	}

	ctx, stop := context.WithTimeout(context.Background(), time.Millisecond)
	defer stop()
	<-ctx.Done()
	s2 := &clientStream{ctx: ctx, c: make(chan *reply, 1)}
	if _, err := s2.recv(); statusCode(err) != codes.Unavailable {
		t.Errorf("deadline: code = %v, want Unavailable (err = %v)", statusCode(err), err)
	}
}

// TestClientStreamRecvReportsACanceledOnAClosedSlot covers the guard branch: the
// slot is never closed today, and if it were, a parked recv would report
// Canceled rather than a nil reply.
func TestClientStreamRecvReportsACanceledOnAClosedSlot(t *testing.T) {
	s, cancel := newClientStream(7)
	defer cancel()
	close(s.c)
	if _, err := s.recv(); statusCode(err) != codes.Canceled {
		t.Errorf("code = %v, want Canceled (err = %v)", statusCode(err), err)
	}
}

// TestClientStreamCloseSendDeregistersOnce covers the half-close: the stream is
// deregistered on the first call and the second skips the delete.
func TestClientStreamCloseSendDeregistersOnce(t *testing.T) {
	s, cancel := newClientStream(8)
	defer cancel()
	deleted := 0
	s.deleteStream = func(id uint32) {
		deleted++
		if id != 8 {
			t.Errorf("deleteStream(%d), want 8", id)
		}
	}
	if err := s.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	if err := s.CloseSend(); err != nil {
		t.Fatalf("second CloseSend: %v", err)
	}
	if deleted != 1 {
		t.Errorf("deregistered %d times, want 1", deleted)
	}
}

// TestClientStreamCloseIsRepeatable covers the teardown: Close cancels the context
// and a second call is harmless.
func TestClientStreamCloseIsRepeatable(t *testing.T) {
	s, cancel := newClientStream(9)
	defer cancel()
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-s.Context().Done():
	default:
		t.Error("Close did not cancel the stream context")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
