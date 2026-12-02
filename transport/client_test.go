package transport

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// dialTestClient dials a throwaway listener and returns the client plus the
// channel on the serving end, so a test can answer each call by hand.
func dialTestClient(t *testing.T, opts ...Option) (*client, *channel) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			accepted <- nil
			return
		}
		accepted <- c
	}()

	rt, err := DialContext(context.Background(), l.Addr().String(), opts...)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	s := <-accepted
	if s == nil {
		t.Fatal("accept the serving end")
	}
	peer := newChannel(s, opts...)
	t.Cleanup(func() { _ = peer.Close() })
	return rt.(*client), peer
}

// readCall reads one request off the serving end: the header frame, then the
// payload frame.
func readCall(t *testing.T, peer *channel) (*api.CallOptions, []byte) {
	t.Helper()
	req := readHeader(t, peer)
	return req, readFrame(t, peer)
}

// writeReply answers req with code, desc and an already-encoded payload. The reply
// repeats the request's stream id and subtype, which is what the built-in
// dispatcher does.
func writeReply(t *testing.T, peer *channel, req *api.CallOptions, code codes.Code, desc string, payload []byte) {
	t.Helper()
	name := req.EncodingName
	if name == "" {
		name = encoding.Name
	}
	hdr := &api.CallOptions{
		StreamID:     req.StreamID,
		EncodingName: name,
		Code:         uint32(code),
		Desc:         desc,
	}
	if err := peer.Send(headerBytes(t, hdr), payload); err != nil {
		t.Errorf("write reply: %v", err)
	}
}

// TestDialContextAppliesTheOptions covers the dial path: the options reach both the
// connection's channel and the client's own Options, and the built-in codec is
// registered under encoding.Name.
func TestDialContextAppliesTheOptions(t *testing.T) {
	c, peer := dialTestClient(t, WithMaxStreams(2), WithTimeout(4*time.Second), WithReadTimeout(2*time.Second), WithWriteTimeout(time.Second))

	// maxStreams is read under the lock the receive loop takes in Close: the loop may
	// already have torn the connection down, and Close zeroes the limit as its closed
	// marker.
	c.Lock()
	got := c.maxStreams
	c.Unlock()
	if got != 2 {
		t.Errorf("maxStreams = %d, want 2", got)
	}
	if got := c.timeout; got != 4*time.Second {
		t.Errorf("timeout = %v, want 4s", got)
	}
	if got := c.readTimeout; got != 2*time.Second {
		t.Errorf("client readTimeout = %v, want 2s", got)
	}
	if got := c.keepalive; got != defaultKeepalive {
		t.Errorf("keepalive = %v, want the package default", got)
	}
	if _, err := c.GetCodec(encoding.Name); err != nil {
		t.Errorf("the built-in codec is not registered: %v", err)
	}
	if got := peer.readTimeout; got != 2*time.Second {
		t.Errorf("serving readTimeout = %v, want 2s", got)
	}
}

// TestDialContextLetsACallerEntryWinTheBuiltInName covers the registry order: the
// built-in entry is appended after every option, and GetCodec returns the first
// match, so a caller entry registered under encoding.Name is what a call resolves.
func TestDialContextLetsACallerEntryWinTheBuiltInName(t *testing.T) {
	custom := &protoNamedCodec{}
	c, _ := dialTestClient(t, WithCodec(custom))

	codec, err := c.GetCodec(encoding.Name)
	if err != nil {
		t.Fatalf("GetCodec(%q): %v", encoding.Name, err)
	}
	if _, err := codec.Marshal(&api.EchoRequest{Message: "hi"}); err != nil {
		t.Fatalf("Marshal through the resolved entry: %v", err)
	}
	if custom.called.Load() != 1 {
		t.Errorf("the caller entry handled %d values, want 1", custom.called.Load())
	}
}

// TestCreateUnaryAllocatesOddIDs covers the id sequence: the first call gets 1 and
// each later one advances by two, so every unary id stays odd.
func TestCreateUnaryAllocatesOddIDs(t *testing.T) {
	c, _ := dialTestClient(t)

	want := []uint32{1, 3, 5}
	for i, id := range want {
		u, err := c.createUnary(context.Background())
		if err != nil {
			t.Fatalf("createUnary #%d: %v", i+1, err)
		}
		if u.id != id {
			t.Errorf("call #%d id = %d, want %d", i+1, u.id, id)
		}
		if id%2 == 0 {
			t.Errorf("id %d is even, want an odd unary id", id)
		}
		_ = u.CloseSend()
	}
	if got := c.unaryID; got != 7 {
		t.Errorf("unaryID = %d after three calls, want 7", got)
	}
}

// TestCreateUnaryRefusesBeyondTheLimit covers the cap: the call after maxStreams
// is refused with ResourceExhausted instead of overrunning the table.
func TestCreateUnaryRefusesBeyondTheLimit(t *testing.T) {
	c, _ := dialTestClient(t, WithMaxStreams(1))

	u, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("first createUnary: %v", err)
	}
	if _, err := c.createUnary(context.Background()); err == nil {
		t.Fatal("createUnary succeeded past the limit")
	} else if code := status.Code(err); code != codes.ResourceExhausted {
		t.Errorf("over-limit error code = %v, want ResourceExhausted", code)
	}
	_ = u.CloseSend()
}

// TestCreateUnaryRefusesAClosedTransport covers the closed marker: Close zeroes
// the limit, and every later call reports Unavailable instead of allocating a
// stream nothing would dispatch.
func TestCreateUnaryRefusesAClosedTransport(t *testing.T) {
	c, _ := dialTestClient(t)

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, err := c.createUnary(context.Background())
	if err == nil {
		t.Fatal("createUnary succeeded after Close")
	}
	if code := status.Code(err); code != codes.Unavailable {
		t.Errorf("closed transport error code = %v, want Unavailable", code)
	}
}

// TestCreateUnaryClampsTheDeadline covers the call budget: the context is cut at
// readTimeout when the caller named nothing, and at the caller's deadline when
// that is nearer.
func TestCreateUnaryClampsTheDeadline(t *testing.T) {
	c, _ := dialTestClient(t, WithReadTimeout(time.Second))

	u, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	dl, ok := u.ctx.Deadline()
	if !ok {
		t.Fatal("the call context has no deadline")
	}
	if until := time.Until(dl); until > time.Second {
		t.Errorf("call deadline is %v out, want at most the 1s read timeout", until)
	}
	_ = u.CloseSend()

	near := time.Now().Add(100 * time.Millisecond)
	ctx, cancel := context.WithDeadline(context.Background(), near)
	defer cancel()
	u, err = c.createUnary(ctx)
	if err != nil {
		t.Fatalf("createUnary under a caller deadline: %v", err)
	}
	dl, ok = u.ctx.Deadline()
	if !ok || dl.After(near.Add(10*time.Millisecond)) {
		t.Errorf("call deadline = %v, want the caller's %v", dl, near)
	}
	_ = u.CloseSend()
}

// TestGetAndDeleteStream covers the table lookups the receive loop and the
// half-close use.
func TestGetAndDeleteStream(t *testing.T) {
	c, _ := dialTestClient(t)

	u, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	if got := c.getStream(u.id); got != u {
		t.Errorf("getStream(%d) = %v, want the call", u.id, got)
	}
	c.deleteStream(u.id)
	if got := c.getStream(u.id); got != nil {
		t.Errorf("getStream(%d) = %v after delete, want nil", u.id, got)
	}
}

// TestRoundTripCarriesTheCallToThePeer covers the request the wire carries: the
// allocated stream id, the method, the metadata pairs and the deadline folded into
// the header timeout.
func TestRoundTripCarriesTheCallToThePeer(t *testing.T) {
	c, peer := dialTestClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = metadata.AppendToContext(ctx, "k", "v")

	go func() {
		req, payload := readCall(t, peer)
		if got := string(payload); got != "body" {
			t.Errorf("request payload = %q, want body", got)
		}
		if req.StreamID == 0 {
			t.Error("request header carries no stream id")
		}
		if got := req.EncodingName; got != encoding.Name {
			t.Errorf("request subtype = %q, want %q", got, encoding.Name)
		}
		if req.Timeout <= 0 {
			t.Errorf("request timeout = %d, want the folded deadline", req.Timeout)
		}
		if len(req.Metadatas) != 2 || req.Metadatas[0] != "k" {
			t.Errorf("request metadata = %v, want k v", req.Metadatas)
		}
		writeReply(t, peer, req, codes.OK, "", []byte("answer"))
	}()

	b, err := c.RoundTrip(ctx, []byte("body"), &CallOptions{FullMethodName: "/api.EchoService/Echo"})
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer b.Free()
	if got := string(b.ReadOnlyData()); got != "answer" {
		t.Errorf("reply = %q, want answer", got)
	}
}

// TestRoundTripReportsAFailedStatus covers the status path: a reply code other
// than OK is freed by RoundTrip and comes back as a status error carrying the
// description the peer sent.
func TestRoundTripReportsAFailedStatus(t *testing.T) {
	c, peer := dialTestClient(t)

	go func() {
		req, _ := readCall(t, peer)
		writeReply(t, peer, req, codes.Internal, "boom", []byte{})
	}()

	b, err := c.RoundTrip(context.Background(), []byte("body"))
	if err == nil {
		t.Fatal("RoundTrip accepted a failed reply")
	}
	if b != nil {
		t.Error("RoundTrip returned a buffer with an error")
	}
	if code := status.Code(err); code != codes.Internal {
		t.Errorf("error code = %v, want Internal", code)
	}
	if msg := status.Convert(err).Message(); msg != "boom" {
		t.Errorf("error message = %q, want boom", msg)
	}
}

// TestRoundTripReportsAMissingBuiltInCodec covers the registry guard: a transport
// that never registered its built-in entry fails the call before it allocates a
// stream, because the peer could not decode the header anyway.
func TestRoundTripReportsAMissingBuiltInCodec(t *testing.T) {
	c := &client{streams: make(map[uint32]ClientStream)}

	_, err := c.RoundTrip(context.Background(), []byte("body"))
	if err == nil {
		t.Fatal("RoundTrip succeeded without a built-in codec")
	}
	if code := status.Code(err); code != codes.Unimplemented {
		t.Errorf("error code = %v, want Unimplemented", code)
	}
}

// TestInvokeRoundTripsAProtoMessage covers the unary entry point: the request is
// encoded with the built-in codec, sent as a payload, and the reply is decoded
// into the caller's message.
func TestInvokeRoundTripsAProtoMessage(t *testing.T) {
	c, peer := dialTestClient(t)

	go func() {
		req, payload := readCall(t, peer)
		var in api.EchoRequest
		if err := (&defaultCodec{}).Unmarshal(emptyBuffer(payload), &in); err != nil {
			t.Errorf("decode the request: %v", err)
			return
		}
		if in.Message != "hi" {
			t.Errorf("request message = %q, want hi", in.Message)
			return
		}
		out, err := (&defaultCodec{}).Marshal(&api.EchoResponse{Message: in.Message + "!"})
		if err != nil {
			t.Errorf("encode the reply: %v", err)
			return
		}
		defer out.Free()
		writeReply(t, peer, req, codes.OK, "", out.ReadOnlyData())
	}()

	var resp api.EchoResponse
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}
}

// TestInvokeReportsADecodeFailure covers the reply decode: bytes that are not the
// message the caller asked for fail the call instead of leaving a zero value
// behind.
func TestInvokeReportsADecodeFailure(t *testing.T) {
	c, peer := dialTestClient(t)

	go func() {
		req, _ := readCall(t, peer)
		// 0xFF is not a valid protobuf field: decoding into a message fails.
		writeReply(t, peer, req, codes.OK, "", []byte{0xff})
	}()

	var resp api.EchoResponse
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{}, &resp); err == nil {
		t.Fatal("Invoke accepted a payload it could not decode")
	}
}

// TestPingTreatsUnimplementedAsAlive covers the health check: a peer that answers
// the methodless ping with Unimplemented has proven the connection works, so
// Ping reports success.
func TestPingTreatsUnimplementedAsAlive(t *testing.T) {
	c, peer := dialTestClient(t)

	go func() {
		req, _ := readCall(t, peer)
		writeReply(t, peer, req, codes.Unimplemented, "", []byte{})
	}()

	if err := c.Ping(context.Background()); err != nil {
		t.Errorf("Ping = %v, want nil", err)
	}
}

// TestPingPropagatesOtherErrors covers the other outcome: a peer that fails the
// ping some other way is reported as it answered, not folded into success.
func TestPingPropagatesOtherErrors(t *testing.T) {
	c, peer := dialTestClient(t)

	go func() {
		req, _ := readCall(t, peer)
		writeReply(t, peer, req, codes.ResourceExhausted, "busy", []byte{})
	}()

	err := c.Ping(context.Background())
	if err == nil {
		t.Fatal("Ping folded a failure into success")
	}
	if code := status.Code(err); code != codes.ResourceExhausted {
		t.Errorf("Ping error code = %v, want ResourceExhausted", code)
	}
}

// TestPingFreesASuccessfulPayload covers the odd path: a peer that answers the
// methodless ping with OK and a body still leaves Ping with nothing to report —
// the payload is dropped by Ping, not by RoundTrip.
func TestPingFreesASuccessfulPayload(t *testing.T) {
	c, peer := dialTestClient(t)

	go func() {
		req, _ := readCall(t, peer)
		writeReply(t, peer, req, codes.OK, "", []byte("unexpected"))
	}()

	if err := c.Ping(context.Background()); err != nil {
		t.Errorf("Ping = %v, want nil", err)
	}
}

// TestReceiveLoopDiscardsAFrameForAnUnknownCall covers the dispatcher: a frame
// whose stream id is not in the table is dropped so the next frame stays on a
// boundary, and a call made afterwards still succeeds.
func TestReceiveLoopDiscardsAFrameForAnUnknownCall(t *testing.T) {
	c, peer := dialTestClient(t)

	// A reply header and payload for a stream this transport never allocated. The id
	// is even on purpose: allocations only produce odd ids, so 2 can never collide
	// with a live call.
	hdr := &api.CallOptions{StreamID: 2, EncodingName: encoding.Name, Code: uint32(codes.OK)}
	if err := peer.Send(headerBytes(t, hdr), []byte("orphan")); err != nil {
		t.Fatalf("send an orphan frame: %v", err)
	}

	go func() {
		req, _ := readCall(t, peer)
		writeReply(t, peer, req, codes.OK, "", []byte("answer"))
	}()

	b, err := c.RoundTrip(context.Background(), []byte("body"))
	if err != nil {
		t.Fatalf("RoundTrip after an orphan frame: %v", err)
	}
	defer b.Free()
	if got := string(b.ReadOnlyData()); got != "answer" {
		t.Errorf("reply = %q, want answer", got)
	}
}

// TestDialUsesTheBackgroundContext covers the convenience wrapper: it dials with
// the background context and hands back the same transport DialContext builds.
func TestDialUsesTheBackgroundContext(t *testing.T) {
	addr := startServer(t, echoServiceOptions())

	rt, err := Dial(addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	c, ok := rt.(*client)
	if !ok {
		t.Fatalf("Dial returned %T, want *client", rt)
	}
	if _, err := c.GetCodec(encoding.Name); err != nil {
		t.Errorf("the dialed transport has no built-in codec: %v", err)
	}
	if err := rt.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// TestNewStreamIsUnimplemented covers the interface method: the transport carries
// unary calls only, so a stream request is refused rather than half-served.
func TestNewStreamIsUnimplemented(t *testing.T) {
	c, _ := dialTestClient(t)

	_, err := c.NewStream(context.Background(), &grpc.StreamDesc{}, "/m")
	if err == nil {
		t.Fatal("NewStream handed out a stream")
	}
	if code := status.Code(err); code != codes.Unimplemented {
		t.Errorf("error code = %v, want Unimplemented", code)
	}
}

// TestCloseCancelsEveryLiveCall covers teardown: every call still in the table is
// canceled, the table is emptied, and a second Close changes nothing.
func TestCloseCancelsEveryLiveCall(t *testing.T) {
	c, _ := dialTestClient(t)

	u, err := c.createUnary(context.Background())
	if err != nil {
		t.Fatalf("createUnary: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := u.ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("call context error = %v, want Canceled", err)
	}
	if got := c.getStream(u.id); got != nil {
		t.Errorf("getStream after Close = %v, want nil", got)
	}
	if err := c.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}
