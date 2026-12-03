package transport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// newClientStream builds a detached stream for unit tests: one buffered receive
// slot, a cancellable context and a recording sender.
type newStreamOptions struct {
	call   *api.CallOptions
	sender Sender
}

// newClientStream builds the stream and cleans its context up with the test.
func newClientStream(t *testing.T, o newStreamOptions) *clientStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if o.sender == nil {
		o.sender = &recordSender{}
	}
	if o.call == nil {
		o.call = &api.CallOptions{StreamID: 2, EncodingName: encoding.Name}
	}
	s := &clientStream{
		CallOption: WithCallOptions(o.call),
		Options:    withBuiltinCodec(),
		Sender:     o.sender,
		ctx:        ctx,
		c:          make(chan *reply, 1),
		cancel:     cancel,
	}
	t.Cleanup(cancel)
	return s
}

// TestStreamHeaderAndTrailer covers the metadata accessors: Header reports the
// request pairs, Trailer the last response pairs.
func TestStreamHeaderAndTrailer(t *testing.T) {
	s := newClientStream(t, newStreamOptions{call: &api.CallOptions{
		StreamID:     2,
		EncodingName: encoding.Name,
		Metadatas:    []string{"request-key", "request-value"},
	}})

	md, err := s.Header()
	if err != nil {
		t.Fatalf("Header: %v", err)
	}
	if got := md.Get("request-key"); len(got) != 1 || got[0] != "request-value" {
		t.Errorf("Header metadata = %v, want request-value", md)
	}

	if got := s.Trailer(); len(got) != 0 {
		t.Errorf("Trailer before a reply = %v, want empty", got)
	}
	s.imetadatas = []string{"reply-key", "reply-value"}
	if got := s.Trailer().Get("reply-key"); len(got) != 1 || got[0] != "reply-value" {
		t.Errorf("Trailer metadata = %v, want reply-value", s.Trailer())
	}
}

// TestCloseSendDeletesOnceAndCancels covers the half-close: the stream leaves the
// table once, and the context is canceled even on a repeat.
func TestCloseSendDeletesOnceAndCancels(t *testing.T) {
	s := newClientStream(t, newStreamOptions{})
	deleted := 0
	var deletedID uint32
	s.deleteStream = func(id uint32) {
		deleted++
		deletedID = id
	}

	if err := s.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	if err := s.CloseSend(); err != nil {
		t.Fatalf("second CloseSend: %v", err)
	}
	if deleted != 1 || deletedID != 2 {
		t.Errorf("deleted %d times for id %d, want exactly once for 2", deleted, deletedID)
	}
	select {
	case <-s.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("CloseSend did not cancel the stream context")
	}
}

// TestSendMsgWritesHeaderAndBody covers the outgoing pair: the retained stream id
// and method travel in the header, the message in the payload.
func TestSendMsgWritesHeaderAndBody(t *testing.T) {
	out := &recordSender{}
	s := newClientStream(t, newStreamOptions{
		sender: out,
		call: &api.CallOptions{
			FullMethodName: "/api.EchoService/Echo",
			StreamID:       4,
			EncodingName:   encoding.Name,
			Metadatas:      []string{"m", "1"},
		},
	})

	if err := s.SendMsg(&api.EchoRequest{Message: "out"}); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	if len(out.frames) != 2 {
		t.Fatalf("sent %d frames, want 2", len(out.frames))
	}
	header := headerFrame(t, out.frames[0])
	if header.StreamID != 4 || header.FullMethodName != "/api.EchoService/Echo" || header.EncodingName != encoding.Name {
		t.Errorf("header = %+v, want the retained stream and method", header)
	}
	if len(header.Metadatas) != 2 || header.Metadatas[0] != "m" {
		t.Errorf("header metadata = %v, want m/1", header.Metadatas)
	}
	var body api.EchoRequest
	if err := decodeProtoFrame(t, out.frames[1], &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Message != "out" {
		t.Errorf("body = %q, want out", body.Message)
	}
}

// TestSendMsgRefusesAnEndedStream covers the guard: a canceled stream writes
// nothing.
func TestSendMsgRefusesAnEndedStream(t *testing.T) {
	out := &recordSender{}
	s := newClientStream(t, newStreamOptions{sender: out})
	s.cancel()

	if err := s.SendMsg(&api.EchoRequest{Message: "late"}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if len(out.frames) != 0 {
		t.Errorf("sent %d frames on an ended stream", len(out.frames))
	}
}

// TestSendMsgPropagatesASendFailure covers the connection error.
func TestSendMsgPropagatesASendFailure(t *testing.T) {
	boom := errors.New("write failed")
	s := newClientStream(t, newStreamOptions{sender: &recordSender{err: boom}})
	if err := s.SendMsg(&api.EchoRequest{Message: "x"}); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}

// TestRecvMsgDecodesAnOKReply covers the success path: status checked first, the
// payload decoded, the buffer freed and the reply metadata retained for Trailer.
func TestRecvMsgDecodesAnOKReply(t *testing.T) {
	s := newClientStream(t, newStreamOptions{})
	buf := &trackedBuffer{data: marshalProto(t, &api.EchoResponse{Message: "reply"})}
	s.c <- &reply{
		CallOption: WithCallOptions(&api.CallOptions{
			Code:         uint32(codes.OK),
			EncodingName: encoding.Name,
			Metadatas:    []string{"reply-key", "reply-value"},
		}),
		Buffer: buf,
	}

	var resp api.EchoResponse
	if err := s.RecvMsg(&resp); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if resp.Message != "reply" {
		t.Errorf("reply = %q, want reply", resp.Message)
	}
	if !buf.freed {
		t.Error("the reply buffer was not freed")
	}
	if got := s.Trailer().Get("reply-key"); len(got) != 1 || got[0] != "reply-value" {
		t.Errorf("Trailer = %v, want reply-value", s.Trailer())
	}
}

// TestRecvMsgReportsANonOKReply covers the status path: the peer's code and
// description become a status error.
func TestRecvMsgReportsANonOKReply(t *testing.T) {
	s := newClientStream(t, newStreamOptions{})
	buf := &trackedBuffer{data: []byte("unused")}
	s.c <- &reply{
		CallOption: WithCallOptions(&api.CallOptions{
			Code: uint32(codes.NotFound),
			Desc: "gone",
		}),
		Buffer: buf,
	}

	err := s.RecvMsg(&api.EchoResponse{})
	if status.Code(err) != codes.NotFound {
		t.Errorf("code = %v, want NotFound", status.Code(err))
	}
	if got := status.Convert(err).Message(); got != "gone" {
		t.Errorf("message = %q, want gone", got)
	}
	if !buf.freed {
		t.Error("the reply buffer was not freed")
	}
}

// TestRecvMsgReportsAnUndecodableBody covers a corrupt payload: the decode error
// reaches the caller and the buffer is still freed.
func TestRecvMsgReportsAnUndecodableBody(t *testing.T) {
	s := newClientStream(t, newStreamOptions{})
	buf := &trackedBuffer{data: []byte{0xff, 0xff}}
	s.c <- &reply{
		CallOption: WithCallOptions(&api.CallOptions{Code: uint32(codes.OK), EncodingName: encoding.Name}),
		Buffer:     buf,
	}

	if err := s.RecvMsg(&api.EchoResponse{}); err == nil {
		t.Fatal("RecvMsg decoded invalid bytes")
	}
	if !buf.freed {
		t.Error("the reply buffer was not freed")
	}
}

// TestRecvMsgRefusesAnUnknownSubtype covers a reply that names a codec this side
// does not have: Unimplemented, with the buffer still freed.
func TestRecvMsgRefusesAnUnknownSubtype(t *testing.T) {
	s := newClientStream(t, newStreamOptions{})
	buf := &trackedBuffer{data: []byte("bytes")}
	s.c <- &reply{
		CallOption: WithCallOptions(&api.CallOptions{Code: uint32(codes.OK), EncodingName: "nope"}),
		Buffer:     buf,
	}

	if err := s.RecvMsg(&api.EchoResponse{}); status.Code(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented", status.Code(err))
	}
	if !buf.freed {
		t.Error("the reply buffer was not freed")
	}
}

// TestRecvMsgReturnsTheContextError covers the early guard: an ended stream
// returns its context error before waiting on a reply.
func TestRecvMsgReturnsTheContextError(t *testing.T) {
	canceled := newClientStream(t, newStreamOptions{})
	canceled.cancel()
	if err := canceled.RecvMsg(&api.EchoResponse{}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}

	expired := newClientStream(t, newStreamOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	expired.ctx = ctx
	if err := expired.RecvMsg(&api.EchoResponse{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
}

// TestRecvMapsContextErrorsToStatus covers the blocking wait: cancellation maps
// to Canceled, an expired deadline to Unavailable.
func TestRecvMapsContextErrorsToStatus(t *testing.T) {
	canceled := newClientStream(t, newStreamOptions{})
	canceled.cancel()
	if _, err := canceled.recv(); status.Code(err) != codes.Canceled {
		t.Errorf("cancel code = %v, want Canceled", status.Code(err))
	}

	expired := newClientStream(t, newStreamOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	expired.ctx = ctx
	if _, err := expired.recv(); status.Code(err) != codes.Unavailable {
		t.Errorf("deadline code = %v, want Unavailable", status.Code(err))
	}
}

// TestRecvReportsAClosedChannel covers the guard for a stream whose receive
// channel was closed rather than canceled.
func TestRecvReportsAClosedChannel(t *testing.T) {
	s := newClientStream(t, newStreamOptions{})
	close(s.c)
	if _, err := s.recv(); status.Code(err) != codes.Canceled {
		t.Errorf("code = %v, want Canceled", status.Code(err))
	}
}

// TestAwakeQueuesOneReply covers a successful handoff: Awake leaves the buffer
// for the receiver to free and the reply becomes readable.
func TestAwakeQueuesOneReply(t *testing.T) {
	s := newClientStream(t, newStreamOptions{})
	buf := &trackedBuffer{data: []byte("payload")}
	opt := WithCallOptions(&api.CallOptions{Code: uint32(codes.OK), EncodingName: encoding.Name})

	if err := s.Awake(context.Background(), &sliceRecver{bufs: []Buffer{buf}}, opt); err != nil {
		t.Fatalf("Awake: %v", err)
	}
	if buf.freed {
		t.Error("Awake freed the buffer instead of handing it over")
	}
	r := <-s.c
	if r.Buffer != buf {
		t.Errorf("queued buffer = %v, want the received one", r.Buffer)
	}
	r.Free()
	if !buf.freed {
		t.Error("the receiver's Free did not reach the buffer")
	}
}

// TestAwakeDropsAPayloadWhenTheSlotIsFull covers the overrun rule: the new
// payload is freed and the stream is canceled.
func TestAwakeDropsAPayloadWhenTheSlotIsFull(t *testing.T) {
	s := newClientStream(t, newStreamOptions{})
	s.c <- &reply{Buffer: &trackedBuffer{}}
	buf := &trackedBuffer{data: []byte("second")}

	if err := s.Awake(context.Background(), &sliceRecver{bufs: []Buffer{buf}}, nil); err != nil {
		t.Fatalf("Awake: %v", err)
	}
	if !buf.freed {
		t.Error("the overflow payload was not freed")
	}
	select {
	case <-s.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("Awake did not cancel the overflowing stream")
	}
}

// TestAwakeDropsAPayloadAfterTheStreamEnds covers a late frame: the payload is
// freed and the stream stays closed.
func TestAwakeDropsAPayloadAfterTheStreamEnds(t *testing.T) {
	s := newClientStream(t, newStreamOptions{})
	s.cancel()
	buf := &trackedBuffer{data: []byte("late")}

	if err := s.Awake(context.Background(), &sliceRecver{bufs: []Buffer{buf}}, nil); err != nil {
		t.Fatalf("Awake: %v", err)
	}
	if !buf.freed {
		t.Error("the late payload was not freed")
	}
}

// TestAwakeReturnsAReadFailure covers a broken frame.
func TestAwakeReturnsAReadFailure(t *testing.T) {
	boom := errors.New("frame lost")
	s := newClientStream(t, newStreamOptions{})
	if err := s.Awake(context.Background(), &sliceRecver{err: boom}, nil); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}

// TestStreamContext covers the accessor.
func TestStreamContext(t *testing.T) {
	s := newClientStream(t, newStreamOptions{})
	if s.Context() != s.ctx {
		t.Error("Context did not return the stream context")
	}
}

// TestStreamImplementsClientStream covers the interface promise.
func TestStreamImplementsClientStream(t *testing.T) {
	var _ grpc.ClientStream = (*clientStream)(nil)
}
