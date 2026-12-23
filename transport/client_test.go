package transport

import (
	"context"
	"errors"
	"io"
	"net"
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
	ctx := metadata.WithMetadata(context.Background(), metadata.MD{"request-key", "request-value"})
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

func TestDialContextReportsDialFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	endpoint := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	if cc, err := DialContext(context.Background(), endpoint, WithMaxStreams(2)); err == nil {
		_ = cc.Close()
		t.Error("DialContext on a closed port returned no error")
	}
}

func TestDialContextAppliesTransportOptions(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = listener.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		if conn, err := listener.Accept(); err == nil {
			accepted <- conn
		}
	}()
	cc, err := DialContext(context.Background(), listener.Addr().String(), WithMaxStreams(7), WithTimeout(2*time.Second))
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer func() { _ = cc.Close() }()
	c, ok := cc.(*client)
	if !ok {
		t.Fatalf("DialContext returned %T, want *client", cc)
	}
	// The receive loop starts before DialContext returns and closes the client
	// when the connection breaks, so read what it can touch under the same lock.
	c.RLock()
	maxStreams, timeout, unaryID, streamID := c.maxStreams, c.timeout, c.unaryID, c.streamID
	c.RUnlock()
	if maxStreams != 7 || timeout != 2*time.Second {
		t.Errorf("maxStreams/timeout = %d/%v, want 7/2s", maxStreams, timeout)
	}
	if unaryID != 1 || streamID != 2 {
		t.Errorf("initial ids = %d/%d, want 1/2", unaryID, streamID)
	}
	select {
	case conn := <-accepted:
		_ = conn.Close()
	case <-time.After(time.Second):
		t.Error("server side never accepted the connection")
	}
}

func TestClientInterceptorReportsFrameErrors(t *testing.T) {
	t.Run("malformed header", func(t *testing.T) {
		c, _ := newTestClient()
		defer func() { _ = c.Close() }()
		header := newTestBuffer([]byte("not a protobuf header"))
		if err := c.interceptor(context.Background(), &sliceRecver{buffers: []mem.Buffer{header}}); err == nil {
			t.Error("interceptor accepted a malformed header")
		}
		if header.freed.Load() != 1 {
			t.Errorf("header freed %d times, want 1", header.freed.Load())
		}
	})
	t.Run("payload read failure", func(t *testing.T) {
		c, _ := newTestClient()
		defer func() { _ = c.Close() }()
		header := testMessageBuffer(t, &api.CallOptions{EncodingName: encoding.Name})
		recv := &sliceRecver{buffers: []mem.Buffer{header}, err: io.ErrUnexpectedEOF}
		if err := c.interceptor(context.Background(), recv); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("interceptor error = %v, want UnexpectedEOF", err)
		}
		if header.freed.Load() != 1 {
			t.Errorf("header freed %d times, want 1", header.freed.Load())
		}
	})
}

func TestClientRejectsDuplicatedIDs(t *testing.T) {
	t.Run("unary", func(t *testing.T) {
		c, _ := newTestClient()
		defer func() { _ = c.Close() }()
		c.maxStreams = 10
		if _, err := c.createUnary(context.Background()); err != nil {
			t.Fatalf("createUnary: %v", err)
		}
		c.unaryID = 1
		if _, err := c.createUnary(context.Background()); status.Code(err) != codes.ResourceExhausted {
			t.Errorf("createUnary on an occupied id = %v, want ResourceExhausted", err)
		}
	})
	t.Run("stream", func(t *testing.T) {
		c, _ := newTestClient()
		defer func() { _ = c.Close() }()
		c.maxStreams = 10
		if _, err := c.createStream(context.Background(), "/api.EchoService/Stream"); err != nil {
			t.Fatalf("createStream: %v", err)
		}
		c.streamID = 2
		if _, err := c.createStream(context.Background(), "/api.EchoService/Stream"); status.Code(err) != codes.ResourceExhausted {
			t.Errorf("createStream on an occupied id = %v, want ResourceExhausted", err)
		}
	})
}

func TestClientUnaryRejectsAllocationAtCapacity(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	c.maxStreams = 1
	if _, err := c.createUnary(context.Background()); err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	if _, err := c.createUnary(context.Background()); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("second createUnary = %v, want ResourceExhausted", err)
	}
}

func TestClientInvokeReportsReplyDecodeFailure(t *testing.T) {
	c, sender := newTestClient()
	defer func() { _ = c.Close() }()
	sender.onSend = func([][]byte) error {
		s, ok := c.getStream(1).(*clientStream)
		if !ok {
			t.Error("request stream is not registered")
			return io.ErrClosedPipe
		}
		s.c <- &reply{
			Buffer:     newTestBuffer([]byte("not a protobuf reply")),
			CallOption: WithCallOptions(&api.CallOptions{Code: uint32(codes.OK)}),
		}
		return nil
	}
	var out api.EchoResponse
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{}, &out); err == nil {
		t.Error("Invoke accepted an undecodable reply")
	}
}

func TestClientRoundTripReportsHeaderMarshalFailure(t *testing.T) {
	previous := encoding.GetCodec(encoding.Name)
	t.Cleanup(func() { encoding.RegisterCodecV2(previous) })
	c, sender := newTestClient()
	defer func() { _ = c.Close() }()
	boom := errors.New("marshal")
	encoding.RegisterCodecV1(failingEncoding{err: boom})
	if _, err := c.RoundTrip(context.Background(), api.EchoService_Echo_FullMethodName, nil); !errors.Is(err, boom) {
		t.Errorf("RoundTrip error = %v, want the header marshal failure", err)
	}
	if len(sender.sentCalls()) != 0 {
		t.Error("RoundTrip wrote frames for a header it could not encode")
	}
	if len(c.streams) != 0 {
		t.Error("RoundTrip left its stream registered")
	}
}

func TestClientCreateStreamCarriesContextMetadata(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	ctx := metadata.AppendToContext(context.Background(), "trace-id", "abc")
	s, err := c.createStream(ctx, "/api.EchoService/Stream")
	if err != nil {
		t.Fatalf("createStream: %v", err)
	}
	got := mergedCallOptions(s.CallOption).Metadatas
	if len(got) != 2 || got[0] != "trace-id" || got[1] != "abc" {
		t.Errorf("metadatas = %v, want trace-id/abc", got)
	}
}

func TestClientRoundTripReportsReceiveFailure(t *testing.T) {
	c, sender := newTestClient()
	defer func() { _ = c.Close() }()
	sender.onSend = func([][]byte) error {
		s, ok := c.getStream(1).(*clientStream)
		if !ok {
			t.Error("request stream is not registered")
			return io.ErrClosedPipe
		}
		close(s.c)
		return nil
	}
	if _, err := c.RoundTrip(context.Background(), api.EchoService_Echo_FullMethodName, nil); status.Code(err) != codes.Canceled {
		t.Errorf("RoundTrip error = %v, want Canceled", err)
	}
}
