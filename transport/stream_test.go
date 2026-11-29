package transport

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc/codes"
)

// TestCallOptionsApplyMergesNonZeroFields covers the outgoing header merge: a
// non-zero field replaces what an earlier option put there, a zero one leaves it
// alone, and Metadatas accumulates instead of overriding.
func TestCallOptionsApplyMergesNonZeroFields(t *testing.T) {
	in := &api.CallOptions{FullMethodName: "/kept", Timeout: 7, StreamID: 3}
	out := api.CallOptions{FullMethodName: "/mine", Timeout: 1, StreamID: 9, Encoding: encoding.Name}
	(&CallOptions{Service: "svc", Metadatas: []string{"a", "b"}}).apply(in)
	(&CallOptions{Service: "svc", Metadatas: []string{"a", "b"}}).apply(&out)

	if in.FullMethodName != "/kept" {
		t.Errorf("FullMethodName = %q, want the existing /kept kept", in.FullMethodName)
	}
	if out.FullMethodName != "/mine" {
		t.Errorf("FullMethodName = %q, want the option's /mine", out.FullMethodName)
	}
	if out.StreamID != 9 {
		t.Errorf("StreamID = %d, want the existing 9 kept", out.StreamID)
	}
	if out.Service != "svc" {
		t.Errorf("Service = %q, want svc", out.Service)
	}
	if got := joinPairs(out.Metadatas); got != "a=b" {
		t.Errorf("Metadatas = %q, want a=b", got)
	}
}

// TestCallOptionsKeepTheContentSubtype covers the field that selects the body codec.
// A request header reaches the handler through WithCallOptions and apply, and the
// handler resolves its codec from exactly that field: dropping it leaves every
// request at the empty subtype, which no registry serves.
func TestCallOptionsKeepTheContentSubtype(t *testing.T) {
	in := &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		Encoding:       encoding.Name,
		StreamID:       9,
	}
	var out api.CallOptions
	WithCallOptions(in).apply(&out)
	if out.Encoding != encoding.Name {
		t.Fatalf("Encoding = %q, want %q", out.Encoding, encoding.Name)
	}
}

// TestWithCallOptionsCopiesTheHeader covers the copy the dispatcher hands the
// handler: every field the handler reads travels with it, and the header itself is
// not aliased.
func TestWithCallOptionsCopiesTheHeader(t *testing.T) {
	in := &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		Service:        "api",
		Timeout:        42,
		Metadatas:      []string{"k", "v"},
		StreamID:       5,
		Encoding:       encoding.Name,
	}
	var out api.CallOptions
	WithCallOptions(in).apply(&out)

	if out.FullMethodName != in.FullMethodName || out.Service != in.Service {
		t.Errorf("method/service = %q/%q, want %q/%q", out.FullMethodName, out.Service, in.FullMethodName, in.Service)
	}
	if out.Timeout != 42 || out.StreamID != 5 {
		t.Errorf("timeout/id = %d/%d, want 42/5", out.Timeout, out.StreamID)
	}
	if got := joinPairs(out.Metadatas); got != "k=v" {
		t.Errorf("Metadatas = %q, want k=v", got)
	}
	if out.Encoding != encoding.Name {
		t.Errorf("Encoding = %q, want %q", out.Encoding, encoding.Name)
	}
}

// TestDecodeCallOptionsReadsTheHeader covers the request header decode: it reads
// through the codec it is handed, not through a fixed one, and frees the frame it
// consumed.
func TestDecodeCallOptionsReadsTheHeader(t *testing.T) {
	in := &api.CallOptions{FullMethodName: "/api.EchoService/Echo", StreamID: 7, Timeout: 100}
	buf := countingPayload(mustMarshal(t, in))
	recv := &fakeRecver{frames: []Buffer{buf}}

	out, err := decodeCallOptions(recv, emptyCodec{protoCodec()})
	if err != nil {
		t.Fatalf("decodeCallOptions: %v", err)
	}
	if out.StreamID != 7 || out.Timeout != 100 {
		t.Errorf("header = %d/%d, want 7/100", out.StreamID, out.Timeout)
	}
	if got := buf.freeCount(); got != 1 {
		t.Errorf("frame freed %d times, want 1", got)
	}
}

// TestDecodeCallOptionsPropagatesReadError covers a broken connection: the read
// error is returned as it came.
func TestDecodeCallOptionsPropagatesReadError(t *testing.T) {
	recv := &fakeRecver{err: io.ErrUnexpectedEOF}
	if _, err := decodeCallOptions(recv, emptyCodec{protoCodec()}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("err = %v, want io.ErrUnexpectedEOF", err)
	}
}

// TestDecodeCallOptionsRejectsGarbage covers a header frame the codec cannot read.
func TestDecodeCallOptionsRejectsGarbage(t *testing.T) {
	recv := &fakeRecver{frames: []Buffer{emptyBuffer([]byte{0xff, 0xff, 0xff})}}
	if _, err := decodeCallOptions(recv, emptyCodec{protoCodec()}); err == nil {
		t.Error("decodeCallOptions of garbage returned no error")
	}
}

// TestClientStreamCloseSendDeregistersOnce covers the half-close: the stream leaves
// the table on the first call, and a second call neither re-deletes it nor fails.
func TestClientStreamCloseSendDeregistersOnce(t *testing.T) {
	s, deleted := newStreamUnderTest(&fakeSender{})
	if err := s.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	if err := s.CloseSend(); err != nil {
		t.Fatalf("second CloseSend: %v", err)
	}
	if got := deleted.Load(); got != 1 {
		t.Errorf("deregistrations = %d, want 1", got)
	}
	if s.Context().Err() == nil {
		t.Error("CloseSend did not cancel the stream context")
	}
}

// TestClientStreamCloseIsRepeatable covers the teardown the client performs: cancel
// is idempotent, so a Close after CloseSend is harmless.
func TestClientStreamCloseIsRepeatable(t *testing.T) {
	s, _ := newStreamUnderTest(&fakeSender{})
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if s.Context().Err() == nil {
		t.Error("Close did not cancel the stream context")
	}
}

// TestClientStreamHandleRoutesToSlot covers the demultiplexer's last hop: the
// payload lands in the slot the caller is parked on, and no longer belongs to
// Handle.
func TestClientStreamHandleRoutesToSlot(t *testing.T) {
	s, _ := newStreamUnderTest(&fakeSender{})
	body := countingPayload([]byte("reply"))
	recv := &fakeRecver{frames: []Buffer{body}}

	if err := s.Handle(context.Background(), recv, WithCallOptions(&api.CallOptions{Code: uint32(codes.OK)})); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	select {
	case reply := <-s.c:
		if got := string(reply.ReadOnlyData()); got != "reply" {
			t.Errorf("payload = %q, want reply", got)
		}
	default:
		t.Fatal("Handle did not fill the receive slot")
	}
	if got := body.freeCount(); got != 0 {
		t.Errorf("payload freed %d times, want the caller to own it", got)
	}
}

// TestClientStreamHandleDropsPayloadWhenTheStreamIsClosed covers a reply that arrives
// after the call ended: it goes back to the pool instead of blocking a sender.
func TestClientStreamHandleDropsPayloadWhenTheStreamIsClosed(t *testing.T) {
	s, _ := newStreamUnderTest(&fakeSender{})
	_ = s.Close()
	body := countingPayload([]byte("late"))
	recv := &fakeRecver{frames: []Buffer{body}}

	if err := s.Handle(context.Background(), recv); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := body.freeCount(); got != 1 {
		t.Errorf("payload freed %d times, want 1", got)
	}
	if got := len(s.c); got != 0 {
		t.Errorf("slot holds %d replies, want none", got)
	}
}

// TestClientStreamHandleDropsPayloadWhenTheSlotIsFull covers a second reply on a
// stream that already has one waiting: the extra frame is freed rather than
// overwriting the one the caller will read.
func TestClientStreamHandleDropsPayloadWhenTheSlotIsFull(t *testing.T) {
	s, _ := newStreamUnderTest(&fakeSender{})
	s.c <- &reply{Buffer: countingPayload([]byte("first"))}
	body := countingPayload([]byte("second"))
	recv := &fakeRecver{frames: []Buffer{body}}

	if err := s.Handle(context.Background(), recv); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := body.freeCount(); got != 1 {
		t.Errorf("second payload freed %d times, want 1", got)
	}
	if got := len(s.c); got != 1 {
		t.Errorf("slot holds %d replies, want the first one kept", got)
	}
}

// TestClientStreamRecvReturnsTheQueuedReply covers the read side: a reply already in
// the slot comes back without waiting on the context.
func TestClientStreamRecvReturnsTheQueuedReply(t *testing.T) {
	s, _ := newStreamUnderTest(&fakeSender{})
	want := &reply{Buffer: countingPayload([]byte("done"))}
	s.c <- want

	got, err := s.recv()
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if got != want {
		t.Error("recv returned a different reply than the one queued")
	}
}

// TestClientStreamRecvReportsCanceled covers a closed stream: a parked recv wakes on
// the context and reports Canceled, because the peer's answer will never arrive.
func TestClientStreamRecvReportsCanceled(t *testing.T) {
	s, _ := newStreamUnderTest(&fakeSender{})
	_ = s.Close()

	_, err := s.recv()
	if got := status.Code(err); got != codes.Canceled {
		t.Errorf("recv code = %v, want Canceled (err = %v)", got, err)
	}
}

// TestClientStreamRecvReportsUnavailableOnDeadline covers the timeout branch: an
// expired deadline is reported as Unavailable, which a caller can retry.
func TestClientStreamRecvReportsUnavailableOnDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	s := &clientStream{ctx: ctx, id: 1, c: make(chan *reply, 1), Sender: &fakeSender{}}

	time.Sleep(5 * time.Millisecond)
	_, err := s.recv()
	if got := status.Code(err); got != codes.Unavailable {
		t.Errorf("recv code = %v, want Unavailable (err = %v)", got, err)
	}
}

// TestSenderSendWritesHeaderThenPayload covers the wire shape of one message: the
// header frame first, then the payload, both through the registry the sender carries.
func TestSenderSendWritesHeaderThenPayload(t *testing.T) {
	f := &fakeSender{}
	s := newTestSender(f)

	opts := &CallOptions{StreamID: 3, Code: uint32(codes.OK)}
	if err := s.send(&api.EchoResponse{Message: "x"}, opts); err != nil {
		t.Fatalf("send: %v", err)
	}
	frames := f.sent()
	if len(frames) != 2 {
		t.Fatalf("sent %d frames, want 2", len(frames))
	}
	var header api.CallOptions
	if err := encoding.Unmarshal(frames[0], &header); err != nil {
		t.Fatalf("header decode: %v", err)
	}
	if header.StreamID != 3 || header.Code != uint32(codes.OK) {
		t.Errorf("header = %d/%d, want 3/0", header.StreamID, header.Code)
	}
	var body api.EchoResponse
	if err := encoding.Unmarshal(frames[1], &body); err != nil {
		t.Fatalf("body decode: %v", err)
	}
	if body.Message != "x" {
		t.Errorf("body = %q, want x", body.Message)
	}
}

// TestSenderSendFallsBackToTheBuiltInSubtype covers a reply whose options name no
// subtype: the body still goes out through the built-in entry, so a handler that
// forgets to copy the request's subtype does not produce an unreadable frame.
func TestSenderSendFallsBackToTheBuiltInSubtype(t *testing.T) {
	f := &fakeSender{}
	if err := newTestSender(f).send(&api.EchoResponse{Message: "x"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	frames := f.sent()
	if len(frames) != 2 {
		t.Fatalf("sent %d frames, want 2", len(frames))
	}
	var body api.EchoResponse
	if err := encoding.Unmarshal(frames[1], &body); err != nil {
		t.Fatalf("body decode: %v", err)
	}
	if body.Message != "x" {
		t.Errorf("body = %q, want x", body.Message)
	}
}

// TestSenderSendReportsAnUnknownSubtype covers a body codec the registry does not
// hold: nothing is written, because a frame the peer cannot decode is worse than
// no frame at all.
func TestSenderSendReportsAnUnknownSubtype(t *testing.T) {
	f := &fakeSender{}
	err := newTestSender(f).send(&api.EchoResponse{Message: "x"}, &CallOptions{Encoding: "json"})
	if got := status.Code(err); got != codes.Unimplemented {
		t.Fatalf("send code = %v, want Unimplemented (err = %v)", got, err)
	}
	if got := len(f.sent()); got != 0 {
		t.Errorf("sent %d frames, want none", got)
	}
}

// TestSenderSendReportsAMissingBuiltInCodec covers a registry without the built-in
// entry: the header cannot be marshalled, so send fails before the body is encoded.
func TestSenderSendReportsAMissingBuiltInCodec(t *testing.T) {
	f := &fakeSender{}
	s := newTestSender(f)
	s.Options.registeredCodecs = nil

	if err := s.send(&api.EchoResponse{Message: "x"}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("send = %v, want Unimplemented", err)
	}
	if got := len(f.sent()); got != 0 {
		t.Errorf("sent %d frames, want none", got)
	}
}

// TestSenderSendReportsMarshalError covers a body codec that fails: no frame reaches
// the wire, and the error comes back as itself.
func TestSenderSendReportsMarshalError(t *testing.T) {
	f := &fakeSender{}
	boom := errors.New("boom")
	s := newTestSender(f)
	s.Options.RegisterCodec(fixedCodec{err: boom})

	if err := s.send(&api.Empty{}, &CallOptions{Encoding: "fixed"}); !errors.Is(err, boom) {
		t.Fatalf("send = %v, want %v", err, boom)
	}
	if got := len(f.sent()); got != 0 {
		t.Errorf("sent %d frames, want 0", got)
	}
}

// TestSenderSendPropagatesSendError covers a failing connection: the write error
// comes back as itself.
func TestSenderSendPropagatesSendError(t *testing.T) {
	boom := errors.New("bang")
	if err := newTestSender(&fakeSender{err: boom}).send(&api.Empty{}); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}
