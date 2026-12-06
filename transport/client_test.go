package transport

import (
	"context"
	"errors"
	"testing"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// TestClientAllocatesDisjointIDs verifies odd unary and even stream sequences.
func TestClientAllocatesDisjointIDs(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	u1, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary 1: %v", err)
	}
	s1, err := c.createStream(context.Background())
	if err != nil {
		t.Fatalf("createStream 1: %v", err)
	}
	u2, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary 2: %v", err)
	}
	s2, err := c.createStream(context.Background())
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

// TestClientSharesMaxStreams verifies one common capacity budget.
func TestClientSharesMaxStreams(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	c.maxStreams = 1
	u, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	if _, err := c.createStream(context.Background()); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("createStream at capacity = %v, want ResourceExhausted", err)
	}
	if err := u.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	if _, err := c.createStream(context.Background()); err != nil {
		t.Fatalf("createStream after cleanup: %v", err)
	}
}

// TestNewStreamChecksDescriptorShape verifies rejection and allocation branches.
func TestNewStreamChecksDescriptorShape(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	for _, desc := range []*grpc.StreamDesc{{StreamName: "Download", ServerStreams: true}, {StreamName: "Chat", ClientStreams: true, ServerStreams: true}} {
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

// TestClientInterceptorDrainsUnknownStream verifies frame alignment and release.
func TestClientInterceptorDrainsUnknownStream(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	header := testMessageBuffer(t, &api.CallOptions{StreamID: 0, EncodingName: encoding.Name})
	payload := &testBuffer{data: []byte("orphan")}
	recv := &sliceRecver{buffers: []Buffer{header, payload}}
	if err := c.interceptor(context.Background(), recv, &defaultCodec{}); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if recv.calls != 2 || header.freed != 1 || payload.freed != 1 {
		t.Errorf("calls/frees = %d/%d/%d, want 2/1/1", recv.calls, header.freed, payload.freed)
	}
}

// TestClientInterceptorAwakesMatchingRPC verifies dispatch to the unified stream.
func TestClientInterceptorAwakesMatchingRPC(t *testing.T) {
	c, _ := newTestClient()
	defer func() { _ = c.Close() }()
	u, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	header := testMessageBuffer(t, &api.CallOptions{StreamID: 1, EncodingName: encoding.Name})
	payload := &testBuffer{data: []byte("answer")}
	recv := &sliceRecver{buffers: []Buffer{header, payload}}
	if err := c.interceptor(context.Background(), recv, &defaultCodec{}); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	response, err := u.recv()
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if string(response.ReadOnlyData()) != "answer" || payload.freed != 0 {
		t.Errorf("response/frees = %q/%d", response.ReadOnlyData(), payload.freed)
	}
	response.Free()
}

// TestClientRoundTripForwardsMethodAndReturnsReply covers the synchronous RPC path.
func TestClientRoundTripForwardsMethodAndReturnsReply(t *testing.T) {
	c, sender := newTestClient()
	defer func() { _ = c.Close() }()
	var responsePayload *testBuffer
	sender.onSend = func() {
		s := c.getStream(1).(*clientStream)
		responsePayload = testMessageBuffer(t, &api.EchoResponse{Message: "pong"})
		s.c <- &reply{Buffer: responsePayload, CallOption: WithCallOptions(&api.CallOptions{Code: uint32(codes.OK)})}
	}
	response, err := c.RoundTrip(context.Background(), []byte("request"), &CallOptions{FullMethodName: api.EchoService_Echo_FullMethodName})
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	decoded := &api.EchoResponse{}
	if err := (&defaultCodec{}).Unmarshal(response, decoded); err != nil || decoded.Message != "pong" {
		t.Errorf("response = %q, %v", decoded.Message, err)
	}
	response.Free()
	frames := sender.sentFrames()
	header := &api.CallOptions{}
	if len(frames) != 2 {
		t.Fatalf("RoundTrip wrote %d frames", len(frames))
	}
	if err := (&defaultCodec{}).Unmarshal(emptyBuffer(frames[0]), header); err != nil {
		t.Fatalf("decode request header: %v", err)
	}
	if header.FullMethodName != api.EchoService_Echo_FullMethodName || header.StreamID != 1 || responsePayload.freed != 1 {
		t.Errorf("header/frees = %+v/%d", header, responsePayload.freed)
	}
}

// TestClientRoundTripReturnsPeerStatus verifies error payload release.
func TestClientRoundTripReturnsPeerStatus(t *testing.T) {
	c, sender := newTestClient()
	defer func() { _ = c.Close() }()
	payload := &testBuffer{data: []byte("empty")}
	sender.onSend = func() {
		s := c.getStream(1).(*clientStream)
		s.c <- &reply{Buffer: payload, CallOption: WithCallOptions(&api.CallOptions{Code: uint32(codes.ResourceExhausted), Desc: "busy"})}
	}
	response, err := c.RoundTrip(context.Background(), nil)
	if response != nil || status.Code(err) != codes.ResourceExhausted || payload.freed != 1 {
		t.Errorf("response/error/frees = %v/%v/%d", response, err, payload.freed)
	}
}

// TestClientPingUsesHealthService verifies both health outcomes.
func TestClientPingUsesHealthService(t *testing.T) {
	for _, test := range []struct {
		name string
		code codes.Code
		want codes.Code
	}{{"ok", codes.OK, codes.OK}, {"unimplemented", codes.Unimplemented, codes.Unimplemented}} {
		t.Run(test.name, func(t *testing.T) {
			c, sender := newTestClient()
			defer func() { _ = c.Close() }()
			sawHealthMethod := false
			sender.onSend = func() {
				frames := sender.sentFrames()
				header := &api.CallOptions{}
				if err := (&defaultCodec{}).Unmarshal(emptyBuffer(frames[0]), header); err == nil {
					sawHealthMethod = header.FullMethodName == api.HealthService_Ping_FullMethodName
				}
				s := c.getStream(1).(*clientStream)
				s.c <- &reply{Buffer: testMessageBuffer(t, &api.PingResponse{}), CallOption: WithCallOptions(&api.CallOptions{Code: uint32(test.code)})}
			}
			err := c.Ping(context.Background())
			if !sawHealthMethod {
				t.Error("Ping did not invoke HealthService/Ping")
			}
			if test.want == codes.OK && err != nil {
				t.Errorf("Ping = %v, want nil", err)
			}
			if test.want != codes.OK && status.Code(err) != test.want {
				t.Errorf("Ping code = %v, want %v", status.Code(err), test.want)
			}
		})
	}
}

// TestClientCloseCancelsEveryRPC verifies idempotent teardown.
func TestClientCloseCancelsEveryRPC(t *testing.T) {
	c, sender := newTestClient()
	u, _ := c.createUnary(context.Background())
	s, _ := c.createStream(context.Background())
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if !errors.Is(u.Context().Err(), context.Canceled) || !errors.Is(s.Context().Err(), context.Canceled) {
		t.Errorf("RPC contexts = %v/%v", u.Context().Err(), s.Context().Err())
	}
	if len(c.streams) != 0 || c.maxStreams != 0 || sender.closes != 1 {
		t.Errorf("streams/max/closes = %d/%d/%d", len(c.streams), c.maxStreams, sender.closes)
	}
	if _, err := c.createUnary(context.Background()); status.Code(err) != codes.Unavailable {
		t.Errorf("createUnary after Close = %v", err)
	}
	if _, err := c.createStream(context.Background()); status.Code(err) != codes.Unavailable {
		t.Errorf("createStream after Close = %v", err)
	}
}
