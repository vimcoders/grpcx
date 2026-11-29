package transport

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// TestInvokeRoundTripsThroughTheCodec covers the unary entry point on a stand-in
// connection: the request is encoded, the reply is decoded, and the answer reaches
// the caller.
func TestInvokeRoundTripsThroughTheCodec(t *testing.T) {
	c, a := newClientOnSender(t, replyEcho(t, codes.OK, ""))

	var resp api.EchoResponse
	if err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}

	frames := a.sent()
	if len(frames) != 2 {
		t.Fatalf("wrote %d frames, want a header and a payload", len(frames))
	}
	var header api.CallOptions
	if err := encoding.Unmarshal(frames[0], &header); err != nil {
		t.Fatalf("header decode: %v", err)
	}
	if header.FullMethodName != api.EchoService_Echo_FullMethodName {
		t.Errorf("FullMethodName = %q, want %q", header.FullMethodName, api.EchoService_Echo_FullMethodName)
	}
	if header.Encoding != encoding.Name {
		t.Errorf("Encoding = %q, want %q", header.Encoding, encoding.Name)
	}
	if header.StreamID == 0 {
		t.Error("StreamID = 0, want an allocated id")
	}
	var req api.EchoRequest
	if err := encoding.Unmarshal(frames[1], &req); err != nil {
		t.Fatalf("payload decode: %v", err)
	}
	if req.Message != "hi" {
		t.Errorf("payload = %q, want hi", req.Message)
	}
}

// TestInvokeReportsAPeerStatus covers the failure path: a reply whose code is not
// OK becomes a status error carrying the peer's description, and the payload is
// never decoded into the caller's value.
func TestInvokeReportsAPeerStatus(t *testing.T) {
	c, _ := newClientOnSender(t, replyEcho(t, codes.NotFound, "no such message"))

	var resp api.EchoResponse
	err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp)
	if got := status.Code(err); got != codes.NotFound {
		t.Fatalf("Invoke code = %v, want NotFound (err = %v)", got, err)
	}
	if got := status.Convert(err).Message(); got != "no such message" {
		t.Errorf("Desc = %q, want the peer's description", got)
	}
	if resp.Message != "" {
		t.Errorf("reply = %q, want it left untouched", resp.Message)
	}
}

// TestInvokeReportsAMissingCodec covers a transport that never registered its
// built-in entry: the call fails before anything is written, because a header
// nothing can decode is not worth sending.
func TestInvokeReportsAMissingCodec(t *testing.T) {
	c, a := newClientOnSender(t, nil)
	c.Options.registeredCodecs = nil

	err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{}, &api.EchoResponse{})
	if got := status.Code(err); got != codes.Unimplemented {
		t.Fatalf("Invoke code = %v, want Unimplemented (err = %v)", got, err)
	}
	if got := len(a.sent()); got != 0 {
		t.Errorf("wrote %d frames, want none", got)
	}
}

// TestRoundTripSendsThePayloadAsGiven covers the relay contract: RoundTrip does
// not encode the body, so bytes a caller already holds reach the peer unchanged.
func TestRoundTripSendsThePayloadAsGiven(t *testing.T) {
	c, a := newClientOnSender(t, replyOnSlot(codes.OK, ""))
	payload := []byte{0x00, 0xff, 0x7f}

	if _, err := c.RoundTrip(context.Background(), payload); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	frames := a.sent()
	if got := string(frames[1]); got != string(payload) {
		t.Errorf("payload = %x, want %x", got, payload)
	}
}

// TestRoundTripAppliesCallOptions covers the header fields a caller controls, and
// the subtype RoundTrip writes by default so the peer's built-in codec can read
// the frame.
func TestRoundTripAppliesCallOptions(t *testing.T) {
	c, a := newClientOnSender(t, replyOnSlot(codes.OK, ""))

	if _, err := c.RoundTrip(context.Background(), nil,
		&CallOptions{
			FullMethodName: api.EchoService_Echo_FullMethodName,
			Metadatas:      []string{"k", "v"},
		}); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	var header api.CallOptions
	if err := encoding.Unmarshal(a.sent()[0], &header); err != nil {
		t.Fatalf("header decode: %v", err)
	}
	if header.FullMethodName != api.EchoService_Echo_FullMethodName {
		t.Errorf("FullMethodName = %q, want the option's value", header.FullMethodName)
	}
	if got := joinPairs(header.Metadatas); got != "k=v" {
		t.Errorf("Metadatas = %q, want k=v", got)
	}
	if header.Encoding != encoding.Name {
		t.Errorf("Encoding = %q, want the default %q", header.Encoding, encoding.Name)
	}
}

// TestRoundTripLetsACallerOverrideTheSubtype covers the option's precedence: a
// codec registered under another name can be selected per call, so RoundTrip's
// default does not lock the header to the built-in entry.
func TestRoundTripLetsACallerOverrideTheSubtype(t *testing.T) {
	c, a := newClientOnSender(t, replyOnSlot(codes.OK, ""))
	c.Options.RegisterCodec(fixedCodec{out: []byte("F")})

	if _, err := c.RoundTrip(context.Background(), nil, &CallOptions{Encoding: "fixed"}); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	var header api.CallOptions
	if err := encoding.Unmarshal(a.sent()[0], &header); err != nil {
		t.Fatalf("header decode: %v", err)
	}
	if header.Encoding != "fixed" {
		t.Errorf("Encoding = %q, want fixed", header.Encoding)
	}
}

// TestRoundTripFoldsTheContextDeadline covers the deadline the peer sees: the
// header carries the remaining time, so a slow handler can stop before the caller
// gives up.
func TestRoundTripFoldsTheContextDeadline(t *testing.T) {
	c, a := newClientOnSender(t, replyOnSlot(codes.OK, ""))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := c.RoundTrip(ctx, nil); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	var header api.CallOptions
	if err := encoding.Unmarshal(a.sent()[0], &header); err != nil {
		t.Fatalf("header decode: %v", err)
	}
	if header.Timeout <= 0 || header.Timeout > 1000 {
		t.Errorf("Timeout = %dms, want (0, 1000]", header.Timeout)
	}
}

// TestRoundTripAppendsContextMetadata covers the metadata on the wire: it is
// appended to Metadatas as key/value pairs, which is the flat shape the header
// carries.
func TestRoundTripAppendsContextMetadata(t *testing.T) {
	c, a := newClientOnSender(t, replyOnSlot(codes.OK, ""))
	ctx := metadata.WithMetadata(context.Background(), metadata.MD{"trace": "abc"})

	if _, err := c.RoundTrip(ctx, nil); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	var header api.CallOptions
	if err := encoding.Unmarshal(a.sent()[0], &header); err != nil {
		t.Fatalf("header decode: %v", err)
	}
	if got := joinPairs(header.Metadatas); got != "trace=abc" {
		t.Errorf("Metadatas = %q, want trace=abc", got)
	}
}

// TestRoundTripFreesAFailedReply covers the ownership rule on the error path: the
// peer answers a failed call with an empty body, so the reply buffer goes back to
// the pool here and the caller only gets the status.
func TestRoundTripFreesAFailedReply(t *testing.T) {
	body := countingPayload([]byte("ignored"))
	c, _ := newClientOnSender(t, func(s *clientStream, _ *api.CallOptions, _ []byte) error {
		s.c <- &reply{
			CallOption: WithCallOptions(&api.CallOptions{Code: uint32(codes.Internal), Desc: "boom"}),
			Buffer:     body,
		}
		return nil
	})

	if _, err := c.RoundTrip(context.Background(), nil); status.Code(err) != codes.Internal {
		t.Fatalf("RoundTrip = %v, want Internal", err)
	}
	if got := body.freeCount(); got != 1 {
		t.Errorf("reply freed %d times, want 1", got)
	}
}

// TestRoundTripHandsTheReplyToTheCaller covers the success path: the caller owns
// the buffer and frees it, and RoundTrip does not free it first.
func TestRoundTripHandsTheReplyToTheCaller(t *testing.T) {
	body := countingPayload([]byte("reply"))
	c, _ := newClientOnSender(t, func(s *clientStream, _ *api.CallOptions, _ []byte) error {
		s.c <- &reply{CallOption: WithCallOptions(&api.CallOptions{Code: uint32(codes.OK)}), Buffer: body}
		return nil
	})

	out, err := c.RoundTrip(context.Background(), nil)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if got := string(out.ReadOnlyData()); got != "reply" {
		t.Errorf("payload = %q, want reply", got)
	}
	if got := body.freeCount(); got != 0 {
		t.Errorf("reply freed %d times before the caller, want 0", got)
	}
	out.Free()
}

// TestRoundTripReportsAMissingCodec covers the guard before allocation: a transport
// without the built-in entry fails the call instead of allocating a stream nothing
// can answer.
func TestRoundTripReportsAMissingCodec(t *testing.T) {
	c, _ := newClientOnSender(t, nil)
	c.Options.registeredCodecs = nil

	if _, err := c.RoundTrip(context.Background(), nil); status.Code(err) != codes.Unimplemented {
		t.Fatalf("RoundTrip = %v, want Unimplemented", err)
	}
	if got := len(c.streams); got != 0 {
		t.Errorf("%d streams allocated, want none", got)
	}
}

// TestCreateStreamRefusesAfterClose covers the closed marker: Close zeroes the
// limit, so a later call reports Unavailable instead of allocating a stream that
// could never be served.
func TestCreateStreamRefusesAfterClose(t *testing.T) {
	c, _ := newClientOnSender(t, nil)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.createStream(context.Background()); status.Code(err) != codes.Unavailable {
		t.Fatalf("createStream = %v, want Unavailable", err)
	}
}

// TestCreateStreamCapsAtMaxStreams covers the concurrency cap: a stream past the
// limit is refused, and the ones already open keep their ids.
func TestCreateStreamCapsAtMaxStreams(t *testing.T) {
	c, _ := newClientOnSender(t, nil, WithMaxStreams(1))
	first, err := c.createStream(context.Background())
	if err != nil {
		t.Fatalf("first createStream: %v", err)
	}
	if _, err := c.createStream(context.Background()); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("second createStream = %v, want ResourceExhausted", err)
	}
	if got := c.getStream(first.id); got != first {
		t.Error("the open stream was evicted by the refused call")
	}
}

// TestCreateStreamRefusesAnIdCollision covers the wrap past MaxUint32: an id that
// is already live is refused instead of overwriting the stream holding it.
func TestCreateStreamRefusesAnIdCollision(t *testing.T) {
	c, _ := newClientOnSender(t, nil)
	c.Lock()
	c.streamID = math.MaxUint32
	c.streams[0] = &clientStream{id: 0}
	c.Unlock()

	if _, err := c.createStream(context.Background()); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("createStream = %v, want ResourceExhausted", err)
	}
	if got := c.getStream(0); got == nil {
		t.Error("the stream on the wrapped id was overwritten")
	}
}

// TestCreateStreamCutsAtTheCallerDeadline covers the stream timeout: a deadline
// nearer than the read timeout wins, so a call never outlives its caller's budget.
func TestCreateStreamCutsAtTheCallerDeadline(t *testing.T) {
	c, _ := newClientOnSender(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	s, err := c.createStream(ctx)
	if err != nil {
		t.Fatalf("createStream: %v", err)
	}
	dl, ok := s.Context().Deadline()
	if !ok {
		t.Fatal("stream context has no deadline")
	}
	if left := time.Until(dl); left > 100*time.Millisecond {
		t.Errorf("stream deadline is %v away, want the caller's 50ms", left)
	}
}

// TestCloseIsIdempotentAndClosesTheConnection covers teardown: every live stream is
// closed, the table is emptied, and the connection is closed exactly once however
// many times Close runs.
func TestCloseIsIdempotentAndClosesTheConnection(t *testing.T) {
	c, a := newClientOnSender(t, nil)
	s, _ := c.createStream(context.Background())

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if got := a.closeCount(); got != 1 {
		t.Errorf("connection closed %d times, want 1", got)
	}
	if s.Context().Err() == nil {
		t.Error("the live stream context is still open after Close")
	}
	if got := len(c.streams); got != 0 {
		t.Errorf("%d streams left in the table, want none", got)
	}
}

// TestCloseWakesAParkedCall covers the in-flight call: a recv waiting for a reply
// is woken by Close and reports Canceled rather than a made-up result.
func TestCloseWakesAParkedCall(t *testing.T) {
	c, _ := newClientOnSender(t, nil)

	errs := make(chan error, 1)
	go func() {
		_, err := c.RoundTrip(context.Background(), nil)
		errs <- err
	}()

	// Give the call time to reach recv, then tear the transport down.
	time.Sleep(5 * time.Millisecond)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	select {
	case err := <-errs:
		if got := status.Code(err); got != codes.Canceled {
			t.Errorf("parked call = %v, want Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not wake the parked call")
	}
}

// TestNewStreamIsUnimplemented covers the streaming entry point: grpcx serves
// unary calls only, so the interface method refuses.
func TestNewStreamIsUnimplemented(t *testing.T) {
	c, _ := newClientOnSender(t, nil)
	if _, err := c.NewStream(context.Background(), &grpc.StreamDesc{}, "/x/Y"); status.Code(err) != codes.Unimplemented {
		t.Fatalf("NewStream = %v, want Unimplemented", err)
	}
}

// TestInterceptorDiscardsAFrameForAGoneStream covers frame alignment: the payload
// of a reply whose stream is already gone is still read and freed, so the next
// frame stays on a boundary.
func TestInterceptorDiscardsAFrameForAGoneStream(t *testing.T) {
	c, _ := newClientOnSender(t, nil)
	body := countingPayload([]byte("orphan"))
	recv := &fakeRecver{frames: []Buffer{
		headerFrame(t, &api.CallOptions{StreamID: 99}),
		body,
	}}

	if err := c.interceptor(context.Background(), recv); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if got := recv.remaining(); got != 0 {
		t.Errorf("%d frames left, want the payload consumed", got)
	}
	if got := body.freeCount(); got != 1 {
		t.Errorf("orphan payload freed %d times, want 1", got)
	}
}

// TestInterceptorReportsAReadError covers a broken connection: the read error is
// returned as it came.
func TestInterceptorReportsAReadError(t *testing.T) {
	c, _ := newClientOnSender(t, nil)
	recv := &fakeRecver{err: errors.New("broken")}
	if err := c.interceptor(context.Background(), recv); err == nil {
		t.Fatal("interceptor returned no error on a broken connection")
	}
}

// TestClientHandleStopsOnCancel covers the receive loop: a canceled context ends
// Handle with Canceled and closes the transport.
func TestClientHandleStopsOnCancel(t *testing.T) {
	c, _ := newClientOnSender(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := c.Handle(ctx, &fakeRecver{}); status.Code(err) != codes.Canceled {
		t.Fatalf("Handle = %v, want Canceled", err)
	}
}

// TestPingSwallowsUnimplemented covers the health check: the method-less header
// can only be answered with Unimplemented, and that answer is proof the connection
// is alive, so Ping reports success.
func TestPingSwallowsUnimplemented(t *testing.T) {
	c, _ := newClientOnSender(t, replyOnSlot(codes.Unimplemented, ""))
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

// TestPingPropagatesOtherErrors covers a health check that found a real problem:
// every code but Unimplemented reaches the caller.
func TestPingPropagatesOtherErrors(t *testing.T) {
	c, _ := newClientOnSender(t, replyOnSlot(codes.Unavailable, ""))
	if err := c.Ping(context.Background()); status.Code(err) != codes.Unavailable {
		t.Fatalf("Ping = %v, want Unavailable", err)
	}
}

// TestPingSendsAnEmptyPayload covers the request shape the peer sees: Ping is a
// RoundTrip with a nil body, so the header is method-less and the payload frame is
// zero-length.
func TestPingSendsAnEmptyPayload(t *testing.T) {
	c, a := newClientOnSender(t, replyOnSlot(codes.Unimplemented, ""))
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	frames := a.sent()
	if len(frames) != 2 {
		t.Fatalf("wrote %d frames, want 2", len(frames))
	}
	var header api.CallOptions
	if err := encoding.Unmarshal(frames[0], &header); err != nil {
		t.Fatalf("header decode: %v", err)
	}
	if header.FullMethodName != "" {
		t.Errorf("FullMethodName = %q, want none", header.FullMethodName)
	}
	if header.Encoding != encoding.Name {
		t.Errorf("Encoding = %q, want the default %q", header.Encoding, encoding.Name)
	}
	if len(frames[1]) != 0 {
		t.Errorf("payload is %d bytes, want a zero-length frame", len(frames[1]))
	}
}
