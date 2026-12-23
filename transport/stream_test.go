package transport

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/mem"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

func TestClientStreamSendMsgWritesRetainedHeader(t *testing.T) {
	s, recorder, cancel := newTestClientStream(context.Background())
	defer cancel()
	if err := s.SendMsg(&api.EchoRequest{Message: "chunk"}); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	frames := recorder.sentFrames()
	if len(frames) != 2 {
		t.Fatalf("SendMsg wrote %d frames, want 2", len(frames))
	}
	header := decodeCallOptions(t, frames[0])
	request := &api.EchoRequest{}
	if err := encoding.GetCodec(encoding.Name).Unmarshal(newTestBuffer(frames[1]), request); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if header.StreamID != 2 || header.FullMethodName != "/api.EchoService/Upload" || request.Message != "chunk" {
		t.Errorf("header/body = %+v/%q", header, request.Message)
	}
}

func TestClientStreamAwakeRecvAndMetadata(t *testing.T) {
	s, _, cancel := newTestClientStream(context.Background())
	defer cancel()
	header, err := s.Header()
	if err != nil || len(header.Get("request-key")) != 1 || header.Get("request-key")[0] != "request-value" {
		t.Errorf("Header = %v, %v", header, err)
	}
	payload := testMessageBuffer(t, &api.EchoResponse{Message: "received"})
	option := WithCallOptions(&api.CallOptions{
		Code: uint32(codes.OK), Metadatas: []string{"reply-key", "reply-value"},
	})
	if err := s.Awake(context.Background(), &sliceRecver{buffers: []mem.Buffer{payload}}, option); err != nil {
		t.Fatalf("Awake: %v", err)
	}
	response := &api.EchoResponse{}
	if err := s.RecvMsg(response); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if response.Message != "received" || payload.freed.Load() != 1 {
		t.Errorf("response/payload frees = %q/%d", response.Message, payload.freed.Load())
	}
	if got := s.Trailer(); len(got) != 0 {
		t.Errorf("Trailer = %v, want empty even when the reply carried metadata", got)
	}
}

func TestClientStreamRecvMsgReturnsPeerStatus(t *testing.T) {
	s, _, cancel := newTestClientStream(context.Background())
	defer cancel()
	payload := newTestBuffer([]byte("not a protobuf response"))
	option := WithCallOptions(&api.CallOptions{Code: uint32(codes.ResourceExhausted), Desc: "busy"})
	if err := s.Awake(context.Background(), &sliceRecver{buffers: []mem.Buffer{payload}}, option); err != nil {
		t.Fatalf("Awake: %v", err)
	}
	err := s.RecvMsg(&api.EchoResponse{})
	if status.Code(err) != codes.ResourceExhausted || status.Convert(err).Message() != "busy" || payload.freed.Load() != 1 {
		t.Errorf("RecvMsg error/frees = %v/%d", err, payload.freed.Load())
	}
}

func TestClientStreamRecvMsgUsesReplySubtype(t *testing.T) {
	s, _, cancel := newTestClientStream(context.Background())
	defer cancel()
	WithCodec(staticEncoding{name: "stream-custom", data: []byte("custom-response")})(&s.Options)
	payload := newTestBuffer([]byte("custom-response"))
	option := WithCallOptions(&api.CallOptions{Code: uint32(codes.OK), EncodingName: "stream-custom"})
	if err := s.Awake(context.Background(), &sliceRecver{buffers: []mem.Buffer{payload}}, option); err != nil {
		t.Fatalf("Awake: %v", err)
	}
	var decoded []byte
	if err := s.RecvMsg(&decoded); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if string(decoded) != "custom-response" || payload.freed.Load() != 1 {
		t.Errorf("decoded/frees = %q/%d", decoded, payload.freed.Load())
	}
}

func TestClientStreamRecvMsgUnknownSubtypeFallsBackToProto(t *testing.T) {
	s, _, cancel := newTestClientStream(context.Background())
	defer cancel()
	payload := testMessageBuffer(t, &api.EchoResponse{Message: "fallback"})
	option := WithCallOptions(&api.CallOptions{Code: uint32(codes.OK), EncodingName: "not-registered"})
	if err := s.Awake(context.Background(), &sliceRecver{buffers: []mem.Buffer{payload}}, option); err != nil {
		t.Fatalf("Awake: %v", err)
	}
	var out api.EchoResponse
	if err := s.RecvMsg(&out); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if out.Message != "fallback" || payload.freed.Load() != 1 {
		t.Errorf("response/frees = %q/%d", out.Message, payload.freed.Load())
	}
}

func TestClientStreamAwakeFreesUndeliverablePayload(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		s, _, cancel := newTestClientStream(context.Background())
		cancel()
		payload := newTestBuffer([]byte("late"))
		if err := s.Awake(context.Background(), &sliceRecver{buffers: []mem.Buffer{payload}}, WithCallOptions(&api.CallOptions{})); err != nil {
			t.Fatalf("Awake: %v", err)
		}
		if payload.freed.Load() != 1 {
			t.Errorf("late payload freed %d times", payload.freed.Load())
		}
	})
	t.Run("occupied", func(t *testing.T) {
		s, _, cancel := newTestClientStream(context.Background())
		defer cancel()
		parked := newTestBuffer([]byte("first"))
		s.c <- &reply{Buffer: parked}
		extra := newTestBuffer([]byte("second"))
		if err := s.Awake(context.Background(), &sliceRecver{buffers: []mem.Buffer{extra}}, WithCallOptions(&api.CallOptions{})); err != nil {
			t.Fatalf("Awake: %v", err)
		}
		if extra.freed.Load() != 1 || parked.freed.Load() != 0 || !errors.Is(s.Context().Err(), context.Canceled) {
			t.Errorf("extra/parked/context = %d/%d/%v", extra.freed.Load(), parked.freed.Load(), s.Context().Err())
		}
	})
}

func TestClientStreamAwakePropagatesReceiveFailure(t *testing.T) {
	s, _, cancel := newTestClientStream(context.Background())
	defer cancel()
	if err := s.Awake(context.Background(), &sliceRecver{err: io.ErrUnexpectedEOF}, WithCallOptions(&api.CallOptions{})); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Awake error = %v, want UnexpectedEOF", err)
	}
}

func TestClientStreamCloseSendCancelsAndDeregistersOnce(t *testing.T) {
	s, recorder, cancel := newTestClientStream(context.Background())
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
	if len(recorder.sentCalls()) != 0 {
		t.Error("SendMsg wrote after CloseSend")
	}
}

func TestClientStreamRecvMsgStopsOnEndedStream(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		s, _, cancel := newTestClientStream(context.Background())
		cancel()
		if err := s.RecvMsg(&api.EchoResponse{}); !errors.Is(err, context.Canceled) {
			t.Errorf("RecvMsg error = %v, want context.Canceled", err)
		}
	})
	t.Run("closed receive channel", func(t *testing.T) {
		s, _, cancel := newTestClientStream(context.Background())
		defer cancel()
		close(s.c)
		if err := s.RecvMsg(&api.EchoResponse{}); status.Code(err) != codes.Canceled {
			t.Errorf("RecvMsg error = %v, want Canceled", err)
		}
	})
}

func TestClientStreamRecvMapsTerminalStates(t *testing.T) {
	t.Run("closed channel", func(t *testing.T) {
		s, _, cancel := newTestClientStream(context.Background())
		defer cancel()
		close(s.c)
		if _, err := s.Recv(); status.Code(err) != codes.Canceled {
			t.Errorf("Recv error = %v, want Canceled", err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		s, _, cancel := newTestClientStream(context.Background())
		cancel()
		if _, err := s.Recv(); status.Code(err) != codes.Canceled {
			t.Errorf("Recv error = %v, want Canceled", err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		s, _, streamCancel := newTestClientStream(ctx)
		defer streamCancel()
		if _, err := s.Recv(); status.Code(err) != codes.Unavailable {
			t.Errorf("Recv error = %v, want Unavailable", err)
		}
	})
}
