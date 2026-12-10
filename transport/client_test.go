package transport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/mem"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

func TestClientResolvesHeaderCodecAtCallTime(t *testing.T) {
	previous := encoding.GetCodec(encoding.Name)
	t.Cleanup(func() { encoding.RegisterCodecV2(previous) })

	c, recorder := newTestClient()
	defer func() { _ = c.Close() }()
	stop := errors.New("stop after recording the write")
	recorder.err = stop
	encoding.RegisterCodecV1(staticEncoding{name: encoding.Name, data: []byte("current-header")})

	_, err := c.RoundTrip(context.Background(), "/api.EchoService/Echo", []byte("body"))
	if !errors.Is(err, stop) {
		t.Fatalf("RoundTrip error = %v, want recorded write failure", err)
	}
	frames := recorder.sentFrames()
	if len(frames) != 2 {
		t.Fatalf("Send wrote %d frames, want 2", len(frames))
	}
	if got := string(frames[0]); got != "current-header" {
		t.Errorf("header = %q, want codec registered after client construction", got)
	}
}

func TestClientAllocatesDisjointIDs(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	u1, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary 1: %v", err)
	}
	s1, err := c.createStream(context.Background(), "/api.EchoService/Stream")
	if err != nil {
		t.Fatalf("createStream 1: %v", err)
	}
	u2, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary 2: %v", err)
	}
	s2, err := c.createStream(context.Background(), "/api.EchoService/Stream")
	if err != nil {
		t.Fatalf("createStream 2: %v", err)
	}
	got := []uint32{clientStreamID(u1), clientStreamID(s1), clientStreamID(u2), clientStreamID(s2)}
	want := []uint32{1, 2, 3, 4}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ids = %v, want %v", got, want)
			break
		}
	}
	if len(c.streams) != 4 {
		t.Errorf("table holds %d RPCs, want 4", len(c.streams))
	}
}

func TestClientUnaryContextAndMetadata(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	ctx := metadata.WithMetadata(context.Background(), map[string]string{"request-key": "request-value"})
	s, err := c.createUnary(ctx, &CallOptions{StreamID: 99, FullMethodName: "/explicit"})
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	header := mergedCallOptions(s.CallOption)
	if header.StreamID != 1 || header.FullMethodName != "/explicit" || header.EncodingName != encoding.Name {
		t.Errorf("header = %+v", header)
	}
	if len(header.Metadatas) != 2 || header.Metadatas[0] != "request-key" || header.Metadatas[1] != "request-value" {
		t.Errorf("metadata = %v", header.Metadatas)
	}
	deadline, ok := s.Context().Deadline()
	if !ok || time.Until(deadline) > c.readTimeout {
		t.Errorf("unary deadline = %v/%v, want at most readTimeout", deadline, ok)
	}

	stream, err := c.createStream(context.Background(), "/stream")
	if err != nil {
		t.Fatalf("createStream: %v", err)
	}
	if _, ok := stream.Context().Deadline(); ok {
		t.Error("createStream added a deadline without one on the caller context")
	}
}

func TestClientSharesMaxStreams(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	c.maxStreams = 1
	u, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	if _, err := c.createStream(context.Background(), "/api.EchoService/Stream"); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("createStream at capacity = %v, want ResourceExhausted", err)
	}
	if err := u.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	if _, err := c.createStream(context.Background(), "/api.EchoService/Stream"); err != nil {
		t.Fatalf("createStream after cleanup: %v", err)
	}
}

func TestNewStreamChecksDescriptorShape(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	for _, desc := range []*grpc.StreamDesc{
		{StreamName: "Download", ServerStreams: true},
		{StreamName: "Chat", ClientStreams: true, ServerStreams: true},
	} {
		stream, err := c.NewStream(context.Background(), desc, "/api.EchoService/"+desc.StreamName)
		if stream != nil || status.Code(err) != codes.Unimplemented {
			t.Errorf("NewStream(%s) = %T/%v, want nil/Unimplemented", desc.StreamName, stream, err)
		}
	}
	stream, err := c.NewStream(context.Background(), &grpc.StreamDesc{StreamName: "Upload", ClientStreams: true}, "/api.EchoService/Upload")
	if err != nil {
		t.Fatalf("NewStream(Upload): %v", err)
	}
	s, ok := stream.(*clientStream)
	if !ok || clientStreamID(s) != 2 || c.getStream(2) != s {
		t.Fatalf("NewStream = %T id %d, want registered *clientStream id 2", stream, clientStreamID(s))
	}
	header := mergedCallOptions(s.CallOption)
	if header.FullMethodName != "/api.EchoService/Upload" || header.EncodingName != encoding.Name {
		t.Errorf("stored header = %+v", header)
	}
}

func TestClientInterceptorDrainsUnknownStream(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	header := testMessageBuffer(t, &api.CallOptions{StreamID: 0, EncodingName: encoding.Name})
	payload := newTestBuffer([]byte("orphan"))
	recv := &sliceRecver{buffers: []mem.Buffer{header, payload}}
	if err := c.interceptor(context.Background(), recv); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if recv.calls != 2 || header.freed.Load() != 1 || payload.freed.Load() != 1 {
		t.Errorf("calls/frees = %d/%d/%d, want 2/1/1", recv.calls, header.freed.Load(), payload.freed.Load())
	}
}

func TestClientInterceptorAwakesMatchingRPC(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	u, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	header := testMessageBuffer(t, &api.CallOptions{StreamID: 1, EncodingName: encoding.Name})
	payload := newTestBuffer([]byte("answer"))
	recv := &sliceRecver{buffers: []mem.Buffer{header, payload}}
	if err := c.interceptor(context.Background(), recv); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	response, err := u.Recv()
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if string(response.ReadOnlyData()) != "answer" || payload.freed.Load() != 0 {
		t.Errorf("response/frees = %q/%d", response.ReadOnlyData(), payload.freed.Load())
	}
	response.Free()
}

func TestClientRoundTripForwardsMethodAndReturnsReply(t *testing.T) {
	c, sender := newTestClient()
	defer func() { _ = c.Close() }()
	responsePayload := testMessageBuffer(t, &api.EchoResponse{Message: "pong"})
	sender.onSend = func([][]byte) error {
		s := c.getStream(1).(*clientStream)
		s.c <- &reply{Buffer: responsePayload, CallOption: WithCallOptions(&api.CallOptions{Code: uint32(codes.OK)})}
		return nil
	}
	response, err := c.RoundTrip(context.Background(), api.EchoService_Echo_FullMethodName, []byte("request"), &CallOptions{StreamID: 99})
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	decoded := &api.EchoResponse{}
	if err := encoding.GetCodec(encoding.Name).Unmarshal(response, decoded); err != nil || decoded.Message != "pong" {
		t.Errorf("response = %q, %v", decoded.Message, err)
	}
	response.Free()
	frames := sender.sentFrames()
	if len(frames) != 2 {
		t.Fatalf("RoundTrip wrote %d frames", len(frames))
	}
	header := decodeCallOptions(t, frames[0])
	if header.FullMethodName != api.EchoService_Echo_FullMethodName || header.StreamID != 1 || string(frames[1]) != "request" {
		t.Errorf("header/body = %+v/%q", header, frames[1])
	}
	if responsePayload.freed.Load() != 1 {
		t.Errorf("caller-owned reply freed %d times, want 1", responsePayload.freed.Load())
	}
	if c.getStream(1) != nil {
		t.Error("RoundTrip left its completed stream registered")
	}
}

func TestClientRoundTripReturnsPeerStatus(t *testing.T) {
	c, sender := newTestClient()
	defer func() { _ = c.Close() }()
	payload := newTestBuffer([]byte("empty"))
	sender.onSend = func([][]byte) error {
		s := c.getStream(1).(*clientStream)
		s.c <- &reply{Buffer: payload, CallOption: WithCallOptions(&api.CallOptions{Code: uint32(codes.ResourceExhausted), Desc: "busy"})}
		return nil
	}
	response, err := c.RoundTrip(context.Background(), api.EchoService_Echo_FullMethodName, nil)
	if response != nil || status.Code(err) != codes.ResourceExhausted || payload.freed.Load() != 1 {
		t.Errorf("response/error/frees = %v/%v/%d", response, err, payload.freed.Load())
	}
}

func TestClientRoundTripSendFailureCleansUp(t *testing.T) {
	c, sender := newTestClient()
	boom := errors.New("send")
	sender.err = boom
	response, err := c.RoundTrip(context.Background(), "/api.EchoService/Echo", nil)
	if response != nil || !errors.Is(err, boom) {
		t.Errorf("RoundTrip = %v/%v, want send failure", response, err)
	}
	if len(c.streams) != 0 {
		t.Errorf("streams after send failure = %d, want 0", len(c.streams))
	}
}

func TestClientInvokeRoundTrip(t *testing.T) {
	c, sender := newTestClient()
	defer func() { _ = c.Close() }()
	sender.onSend = func([][]byte) error {
		s := c.getStream(1).(*clientStream)
		s.c <- &reply{
			Buffer:     testMessageBuffer(t, &api.EchoResponse{Message: "invoke"}),
			CallOption: WithCallOptions(&api.CallOptions{Code: uint32(codes.OK)}),
		}
		return nil
	}
	var out api.EchoResponse
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "request"}, &out); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if out.Message != "invoke" {
		t.Errorf("Message = %q, want invoke", out.Message)
	}
	if err := c.Invoke(context.Background(), "/bad", struct{}{}, &out); status.Code(err) != codes.Unimplemented {
		t.Errorf("non-protobuf request code = %v, want Unimplemented", status.Code(err))
	}
}

func TestClientCloseCancelsEveryRPC(t *testing.T) {
	c, sender := newTestClient()
	u, _ := c.createUnary(context.Background())
	s, _ := c.createStream(context.Background(), "/api.EchoService/Stream")
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if !errors.Is(u.Context().Err(), context.Canceled) || !errors.Is(s.Context().Err(), context.Canceled) {
		t.Errorf("RPC contexts = %v/%v", u.Context().Err(), s.Context().Err())
	}
	if len(c.streams) != 0 || c.maxStreams != 0 || sender.closes.Load() != 1 {
		t.Errorf("streams/max/closes = %d/%d/%d", len(c.streams), c.maxStreams, sender.closes.Load())
	}
	if _, err := c.createUnary(context.Background()); status.Code(err) != codes.Unavailable {
		t.Errorf("createUnary after Close = %v", err)
	}
	if _, err := c.createStream(context.Background(), "/api.EchoService/Stream"); status.Code(err) != codes.Unavailable {
		t.Errorf("createStream after Close = %v", err)
	}
}
