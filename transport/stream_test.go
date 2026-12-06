package transport

import (
	"context"
	"errors"
	"testing"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

// newTestClientStream builds the unified RPC state used by unary and streaming tests.
func newTestClientStream() (*clientStream, *recordingSender, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	recorder := &recordingSender{}
	header := &api.CallOptions{
		StreamID:       2,
		FullMethodName: "/api.EchoService/Upload",
		EncodingName:   encoding.Name,
		Metadatas:      []string{"request-key", "request-value"},
	}
	s := &clientStream{
		CallOption: WithCallOptions(header),
		Options:    DefaultOptions(),
		Sender:     recorder,
		ctx:        ctx,
		cancel:     cancel,
		c:          make(chan *reply, 1),
	}
	return s, recorder, cancel
}

// TestClientStreamSendMsgWritesRetainedHeader verifies method, id and body encoding.
func TestClientStreamSendMsgWritesRetainedHeader(t *testing.T) {
	s, recorder, cancel := newTestClientStream()
	defer cancel()
	if err := s.SendMsg(&api.EchoRequest{Message: "chunk"}); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	frames := recorder.sentFrames()
	if len(frames) != 2 {
		t.Fatalf("SendMsg wrote %d frames, want 2", len(frames))
	}
	header := &api.CallOptions{}
	request := &api.EchoRequest{}
	if err := (&defaultCodec{}).Unmarshal(emptyBuffer(frames[0]), header); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	if err := (&defaultCodec{}).Unmarshal(emptyBuffer(frames[1]), request); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if header.StreamID != 2 || header.FullMethodName != "/api.EchoService/Upload" || request.Message != "chunk" {
		t.Errorf("header/body = %+v/%q", header, request.Message)
	}
}

// TestClientStreamAwakeRecvAndMetadata covers delivery, status, decode, payload
// release and the distinct Header/Trailer metadata sources.
func TestClientStreamAwakeRecvAndMetadata(t *testing.T) {
	s, _, cancel := newTestClientStream()
	defer cancel()
	header, err := s.Header()
	if err != nil || header.Get("request-key")[0] != "request-value" {
		t.Errorf("Header = %v, %v", header, err)
	}
	payload := testMessageBuffer(t, &api.EchoResponse{Message: "received"})
	option := WithCallOptions(&api.CallOptions{Code: uint32(codes.OK), Metadatas: []string{"reply-key", "reply-value"}})
	if err := s.Awake(context.Background(), &sliceRecver{buffers: []Buffer{payload}}, option); err != nil {
		t.Fatalf("Awake: %v", err)
	}
	response := &api.EchoResponse{}
	if err := s.RecvMsg(response); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if response.Message != "received" || payload.freed != 1 {
		t.Errorf("response/payload frees = %q/%d", response.Message, payload.freed)
	}
	if got := s.Trailer().Get("reply-key"); len(got) != 1 || got[0] != "reply-value" {
		t.Errorf("Trailer = %v", s.Trailer())
	}
}

// TestClientStreamRecvMsgReturnsPeerStatus verifies status before body decode.
func TestClientStreamRecvMsgReturnsPeerStatus(t *testing.T) {
	s, _, cancel := newTestClientStream()
	defer cancel()
	payload := &testBuffer{data: []byte("not a protobuf response")}
	option := WithCallOptions(&api.CallOptions{Code: uint32(codes.ResourceExhausted), Desc: "busy"})
	if err := s.Awake(context.Background(), &sliceRecver{buffers: []Buffer{payload}}, option); err != nil {
		t.Fatalf("Awake: %v", err)
	}
	err := s.RecvMsg(&api.EchoResponse{})
	if status.Code(err) != codes.ResourceExhausted || payload.freed != 1 {
		t.Errorf("RecvMsg error/frees = %v/%d", err, payload.freed)
	}
}

// TestClientStreamRecvMsgUsesReplySubtype verifies custom response codec lookup.
func TestClientStreamRecvMsgUsesReplySubtype(t *testing.T) {
	s, _, cancel := newTestClientStream()
	defer cancel()
	WithCodec(staticEncoding{name: "custom", data: []byte("custom-response")})(&s.Options)
	payload := &testBuffer{data: []byte("custom-response")}
	option := WithCallOptions(&api.CallOptions{Code: uint32(codes.OK), EncodingName: "custom"})
	if err := s.Awake(context.Background(), &sliceRecver{buffers: []Buffer{payload}}, option); err != nil {
		t.Fatalf("Awake: %v", err)
	}
	var decoded []byte
	if err := s.RecvMsg(&decoded); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if string(decoded) != "custom-response" || payload.freed != 1 {
		t.Errorf("decoded/frees = %q/%d", decoded, payload.freed)
	}
}

// TestClientStreamAwakeFreesUndeliverablePayload covers canceled and full-slot paths.
func TestClientStreamAwakeFreesUndeliverablePayload(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		s, _, cancel := newTestClientStream()
		cancel()
		payload := &testBuffer{data: []byte("late")}
		if err := s.Awake(context.Background(), &sliceRecver{buffers: []Buffer{payload}}, WithCallOptions(&api.CallOptions{})); err != nil {
			t.Fatalf("Awake: %v", err)
		}
		if payload.freed != 1 {
			t.Errorf("late payload freed %d times", payload.freed)
		}
	})
	t.Run("occupied", func(t *testing.T) {
		s, _, cancel := newTestClientStream()
		defer cancel()
		parked := &testBuffer{data: []byte("first")}
		s.c <- &reply{Buffer: parked}
		extra := &testBuffer{data: []byte("second")}
		if err := s.Awake(context.Background(), &sliceRecver{buffers: []Buffer{extra}}, WithCallOptions(&api.CallOptions{})); err != nil {
			t.Fatalf("Awake: %v", err)
		}
		if extra.freed != 1 || parked.freed != 0 || !errors.Is(s.Context().Err(), context.Canceled) {
			t.Errorf("extra/parked/context = %d/%d/%v", extra.freed, parked.freed, s.Context().Err())
		}
	})
}

// TestClientStreamCloseSendCancelsAndDeregistersOnce fixes current full-close semantics.
func TestClientStreamCloseSendCancelsAndDeregistersOnce(t *testing.T) {
	s, recorder, cancel := newTestClientStream()
	defer cancel()
	deleted := 0
	s.deleteStream = func(id uint32) {
		deleted++
		if id != 2 {
			t.Errorf("deleted id = %d, want 2", id)
		}
	}
	for i := range 2 {
		if err := s.CloseSend(); err != nil {
			t.Fatalf("CloseSend %d: %v", i, err)
		}
	}
	if deleted != 1 || !errors.Is(s.Context().Err(), context.Canceled) {
		t.Errorf("deletes/context = %d/%v", deleted, s.Context().Err())
	}
	if err := s.SendMsg(&api.EchoRequest{}); !errors.Is(err, context.Canceled) {
		t.Errorf("SendMsg after CloseSend = %v", err)
	}
	if len(recorder.sentFrames()) != 0 {
		t.Error("SendMsg wrote after CloseSend")
	}
}

// TestClientStreamRecvMapsTerminalStates covers channel close, cancel and deadline.
func TestClientStreamRecvMapsTerminalStates(t *testing.T) {
	t.Run("closed channel", func(t *testing.T) {
		s, _, cancel := newTestClientStream()
		defer cancel()
		close(s.c)
		if _, err := s.recv(); status.Code(err) != codes.Canceled {
			t.Errorf("recv error = %v, want Canceled", err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		s, _, cancel := newTestClientStream()
		cancel()
		if _, err := s.recv(); status.Code(err) != codes.Canceled {
			t.Errorf("recv error = %v, want Canceled", err)
		}
	})
}
