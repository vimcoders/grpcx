package transport

import (
	"context"
	"math"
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

// TestDialConnectsOverTCP covers the plain entry point: Dial resolves an endpoint
// and returns a transport whose receive loop is already running.
func TestDialConnectsOverTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	rt, err := Dial(ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if rt == nil {
		t.Fatal("Dial returned a nil transport")
	}
	if err := rt.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// TestDialContextReportsADialError covers a dial that cannot connect: the error
// comes back instead of a transport with a dead receive loop.
func TestDialContextReportsADialError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	rt, err := DialContext(context.Background(), addr)
	if err == nil {
		_ = rt.Close()
		t.Fatal("DialContext reported no error for a closed port")
	}
	if rt != nil {
		t.Error("DialContext returned a transport alongside the error")
	}
}

// TestDialAppliesOptions covers the second application of opts: they run once for
// the connection and once into the transport's own options, so the registry and the
// limits are the caller's.
func TestDialAppliesOptions(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	rt, err := Dial(ln.Addr().String(), WithTimeout(2*time.Second), WithBufSize(4096))
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = rt.Close() }()
	c, ok := rt.(*client)
	if !ok {
		t.Fatalf("Dial returned %T, want *client", rt)
	}
	if c.timeout != 2*time.Second {
		t.Errorf("timeout = %v, want 2s", c.timeout)
	}
	if c.bufsize != 4096 {
		t.Errorf("bufsize = %d, want 4096", c.bufsize)
	}
	if len(c.registeredCodecs) != 1 || c.registeredCodecs[0].Name() != encoding.Name {
		t.Errorf("registry = %v, want the built-in entry alone", c.registeredCodecs)
	}
}

// TestRoundTripWritesTheHeaderThenReadsTheReply covers the request path end to
// end: one header frame announcing the allocated stream and the built-in subtype,
// one payload frame as given, and the reply payload returned to the caller.
func TestRoundTripWritesTheHeaderThenReadsTheReply(t *testing.T) {
	p := newPipeClient(t)
	seen := make(chan *api.CallOptions, 1)
	go func() { _ = answerPeer(p.peer, codes.OK, "", &api.EchoResponse{Message: "ok"}, seen) }()

	b, err := p.rt.RoundTrip(context.Background(), mustProto(t, &api.EchoRequest{Message: "hi"}),
		&CallOptions{FullMethodName: api.EchoService_Echo_FullMethodName})
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	h := <-seen
	if h.StreamID != 1 {
		t.Errorf("header StreamID = %d, want the first id 1", h.StreamID)
	}
	if h.EncodingName != encoding.Name {
		t.Errorf("header EncodingName = %q, want %q", h.EncodingName, encoding.Name)
	}
	if h.FullMethodName != api.EchoService_Echo_FullMethodName {
		t.Errorf("header FullMethodName = %q, want the method the caller named", h.FullMethodName)
	}
	var resp api.EchoResponse
	if err := (&defaultCodec{}).Unmarshal(b, &resp); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if resp.Message != "ok" {
		t.Errorf("reply body = %q, want ok", resp.Message)
	}
}

// TestRoundTripFoldsTheContextDeadlineIntoTheTimeout covers the header's timeout:
// the caller's deadline is converted to milliseconds, so the peer can bound the
// handler without sharing this side's clock.
func TestRoundTripFoldsTheContextDeadlineIntoTheTimeout(t *testing.T) {
	p := newPipeClient(t)
	seen := make(chan *api.CallOptions, 1)
	go func() { _ = answerPeer(p.peer, codes.OK, "", nil, seen) }()

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if _, err := p.rt.RoundTrip(ctx, nil); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	h := <-seen
	if h.Timeout <= 0 || h.Timeout > 250 {
		t.Errorf("header Timeout = %d, want the caller's deadline in (0, 250]", h.Timeout)
	}
}

// TestRoundTripAppendsContextMetadata covers the metadata path: every pair in the
// context becomes two entries in the header, in insertion order.
func TestRoundTripAppendsContextMetadata(t *testing.T) {
	p := newPipeClient(t)
	seen := make(chan *api.CallOptions, 1)
	go func() { _ = answerPeer(p.peer, codes.OK, "", nil, seen) }()

	ctx := metadata.WithMetadata(context.Background(), metadata.MD{"k": "v"})
	if _, err := p.rt.RoundTrip(ctx, nil); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	h := <-seen
	if len(h.Metadatas) != 2 || h.Metadatas[0] != "k" || h.Metadatas[1] != "v" {
		t.Errorf("header Metadatas = %v, want the context's pair", h.Metadatas)
	}
}

// TestRoundTripCannotMoveTheStreamID covers the one field an option cannot
// replace: a frame aimed at another stream has no entry in this transport's
// table, so the allocated id wins.
func TestRoundTripCannotMoveTheStreamID(t *testing.T) {
	p := newPipeClient(t)
	seen := make(chan *api.CallOptions, 1)
	go func() { _ = answerPeer(p.peer, codes.OK, "", nil, seen) }()

	if _, err := p.rt.RoundTrip(context.Background(), nil, &CallOptions{StreamID: 99}); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if h := <-seen; h.StreamID != 1 {
		t.Errorf("header StreamID = %d, want the allocated 1, not the option's 99", h.StreamID)
	}
}

// TestRoundTripReportsTheReplyStatus covers a peer that answers with a failure:
// the reply buffer goes back to the pool and the caller gets a status error
// carrying the peer's code and description.
func TestRoundTripReportsTheReplyStatus(t *testing.T) {
	p := newPipeClient(t)
	go func() { _ = answerPeer(p.peer, codes.InvalidArgument, "bad request", nil, nil) }()

	_, err := p.rt.RoundTrip(context.Background(), nil)
	if statusCode(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument (err = %v)", statusCode(err), err)
	}
	if got := status.Convert(err).Message(); got != "bad request" {
		t.Errorf("message = %q, want the peer's description", got)
	}
}

// TestRoundTripFailsOnAClosedTransport covers the closed marker: Close zeroes the
// stream limit, so the next call is refused before a stream is allocated.
func TestRoundTripFailsOnAClosedTransport(t *testing.T) {
	p := newPipeClient(t)
	if err := p.rt.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := p.rt.RoundTrip(context.Background(), nil); statusCode(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable (err = %v)", statusCode(err), err)
	}
}

// TestRoundTripRefusesBeyondMaxStreams covers the concurrent-stream cap: with one
// stream live and the limit at one, the next call is refused with
// ResourceExhausted instead of opening a second stream.
func TestRoundTripRefusesBeyondMaxStreams(t *testing.T) {
	p := newPipeClient(t, WithMaxStreams(1))
	p.rt.Lock()
	p.rt.streams[1] = &clientStream{}
	p.rt.streamID = 1
	p.rt.Unlock()

	if _, err := p.rt.RoundTrip(context.Background(), nil); statusCode(err) != codes.ResourceExhausted {
		t.Errorf("code = %v, want ResourceExhausted (err = %v)", statusCode(err), err)
	}
}

// TestRoundTripRefusesAStreamIDCollision covers the wrap: an id counter at
// MaxUint32 advances to zero, and a live stream already holding that slot is not
// overwritten.
func TestRoundTripRefusesAStreamIDCollision(t *testing.T) {
	p := newPipeClient(t)
	p.rt.Lock()
	p.rt.streamID = math.MaxUint32
	p.rt.streams[0] = &clientStream{}
	p.rt.Unlock()

	if _, err := p.rt.RoundTrip(context.Background(), nil); statusCode(err) != codes.ResourceExhausted {
		t.Errorf("code = %v, want ResourceExhausted (err = %v)", statusCode(err), err)
	}
}

// TestCreateStreamClampsTheCallerDeadline covers the stream budget: a caller
// deadline nearer than the read timeout cuts the stream short, and a further one
// never widens it.
func TestCreateStreamClampsTheCallerDeadline(t *testing.T) {
	c := &client{Options: *builtInOptions(), streams: make(map[uint32]*clientStream)}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	s, err := c.createStream(ctx)
	if err != nil {
		t.Fatalf("createStream: %v", err)
	}
	dl, ok := s.Context().Deadline()
	if !ok {
		t.Fatal("stream context carries no deadline")
	}
	if left := time.Until(dl); left > 150*time.Millisecond {
		t.Errorf("stream deadline is %v away, want the caller's 100ms", left)
	}
	if got := time.Until(dl); got > c.readTimeout {
		t.Errorf("stream deadline is %v away, want it inside the read timeout %v", got, c.readTimeout)
	}
}

// TestNewStreamIsUnimplemented covers the interface stub: grpcx serves unary
// calls only, so a stream request is rejected without touching the connection.
func TestNewStreamIsUnimplemented(t *testing.T) {
	c := &client{Options: *builtInOptions(), streams: make(map[uint32]*clientStream)}
	s, err := c.NewStream(context.Background(), &grpc.StreamDesc{}, "/svc/Stream")
	if statusCode(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
	if s != nil {
		t.Errorf("stream = %v, want nil", s)
	}
}

// TestDeleteStreamRemovesTheEntry covers the deregistration a half-close performs,
// so no later frame is routed to a finished call.
func TestDeleteStreamRemovesTheEntry(t *testing.T) {
	c := &client{Options: *builtInOptions(), streams: make(map[uint32]*clientStream)}
	s, err := c.createStream(context.Background())
	if err != nil {
		t.Fatalf("createStream: %v", err)
	}
	c.deleteStream(s.id)
	if got := c.getStream(s.id); got != nil {
		t.Errorf("getStream(%d) = %v, want nil after delete", s.id, got)
	}
}

// TestInvokeRoundTripsThroughTheBuiltInCodec covers the grpc entry point: the
// request is marshalled, sent by RoundTrip and the reply unmarshalled into the
// caller's value.
func TestInvokeRoundTripsThroughTheBuiltInCodec(t *testing.T) {
	p := newPipeClient(t)
	go func() { _ = answerPeer(p.peer, codes.OK, "", &api.EchoResponse{Message: "ok"}, nil) }()

	var resp api.EchoResponse
	if err := p.rt.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.Message != "ok" {
		t.Errorf("reply = %q, want ok", resp.Message)
	}
}

// TestInvokeReportsAMarshalError covers a request the built-in codec cannot
// encode: the call fails before a stream is opened, so no frame reaches the wire.
func TestInvokeReportsAMarshalError(t *testing.T) {
	c := &client{Options: *builtInOptions(), streams: make(map[uint32]*clientStream)}
	err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, "not a proto message", &api.EchoResponse{})
	if statusCode(err) != codes.Unimplemented {
		t.Errorf("code = %v, want the codec's refusal (err = %v)", statusCode(err), err)
	}
}

// TestInvokeReportsAStatusFromThePeer covers a peer that fails the call: the
// status error comes back from Invoke, and the caller's value is left alone.
func TestInvokeReportsAStatusFromThePeer(t *testing.T) {
	p := newPipeClient(t)
	go func() { _ = answerPeer(p.peer, codes.FailedPrecondition, "nope", nil, nil) }()

	var resp api.EchoResponse
	err := p.rt.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &resp)
	if statusCode(err) != codes.FailedPrecondition {
		t.Fatalf("code = %v, want FailedPrecondition (err = %v)", statusCode(err), err)
	}
	if resp.Message != "" {
		t.Errorf("reply = %q, want it untouched", resp.Message)
	}
}

// TestInvokeRefusesWithoutABuiltInCodec covers a transport whose registry never
// got its built-in entry: the request cannot be encoded, so the call fails before
// a stream is opened.
func TestInvokeRefusesWithoutABuiltInCodec(t *testing.T) {
	c := &client{Options: DefaultOptions(), streams: make(map[uint32]*clientStream)}
	err := c.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &api.EchoResponse{})
	if statusCode(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
}

// TestInvokeReportsAnUnmarshalError covers a reply the caller cannot carry: the
// same codec that encoded the request is asked to decode into a value that is
// not a proto.Message, so the call fails after the wire already answered.
func TestInvokeReportsAnUnmarshalError(t *testing.T) {
	p := newPipeClient(t)
	go func() { _ = answerPeer(p.peer, codes.OK, "", &api.EchoResponse{Message: "ok"}, nil) }()

	var out string
	err := p.rt.Invoke(context.Background(), api.EchoService_Echo_FullMethodName, &api.EchoRequest{Message: "hi"}, &out)
	if statusCode(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
}

// TestRoundTripRefusesWithoutABuiltInCodec covers the header encode failing before
// a stream is allocated: a transport with no entry under encoding.Name writes
// nothing at all.
func TestRoundTripRefusesWithoutABuiltInCodec(t *testing.T) {
	c := &client{Options: DefaultOptions(), streams: make(map[uint32]*clientStream)}
	if _, err := c.RoundTrip(context.Background(), nil); statusCode(err) != codes.Unimplemented {
		t.Errorf("code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
}

// TestRoundTripReportsAWriteError covers a peer that is gone before the request is
// written: the channel reports Unavailable and the stream is deregistered on the
// way out.
func TestRoundTripReportsAWriteError(t *testing.T) {
	p := newPipeClient(t)
	_ = p.peer.Close()
	if _, err := p.rt.RoundTrip(context.Background(), nil); err == nil {
		t.Fatal("RoundTrip reported no error for a closed peer")
	}
}

// TestRoundTripReportsAHeaderMarshalError covers a header the built-in entry
// cannot encode: the stream is already allocated, so the half-close deregisters it
// on the way out and nothing is written.
func TestRoundTripReportsAHeaderMarshalError(t *testing.T) {
	o := DefaultOptions()
	o.RegisterCodec(&byteCodec{name: encoding.Name, err: status.Internal.Err()})
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	ch := newChannel(local)
	defer func() { _ = ch.Close() }()
	c := &client{Options: o, SendCloser: ch, streams: make(map[uint32]*clientStream)}
	if _, err := c.RoundTrip(context.Background(), nil); statusCode(err) != codes.Internal {
		t.Errorf("code = %v, want Internal (err = %v)", statusCode(err), err)
	}
	c.Lock()
	live := len(c.streams)
	c.Unlock()
	if live != 0 {
		t.Errorf("stream table holds %d entries, want the allocated stream deregistered", live)
	}
}

// TestRoundTripReportsAReadError covers a peer that reads the request and then
// hangs up without answering: the transport's own receive loop notices, closes
// every live stream, and the waiting call wakes with a status error rather than
// sitting out its read timeout.
func TestRoundTripReportsAReadError(t *testing.T) {
	p := newPipeClient(t)
	done := make(chan error, 1)
	go func() {
		_, err := p.rt.RoundTrip(context.Background(), nil)
		done <- err
	}()
	// Drain the request frames, then hang up without a reply. The payload is the
	// zero-length frame of a ping, so the extra read releases the writer.
	go func() {
		_, _ = readFrameRaw(p.peer)
		_, _ = readFrameRaw(p.peer)
		_ = p.peer.Close()
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("RoundTrip reported no error after the peer hung up")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RoundTrip is still waiting for a reply from a closed peer")
	}
}

// TestPingSwallowsUnimplemented covers the health check: the peer has no method
// for an empty header, and that answer is proof enough that the connection is
// alive.
func TestPingSwallowsUnimplemented(t *testing.T) {
	p := newPipeClient(t)
	go func() { _ = answerPeer(p.peer, codes.Unimplemented, "", nil, nil) }()

	if err := p.rt.Ping(context.Background()); err != nil {
		t.Errorf("Ping = %v, want nil for an Unimplemented answer", err)
	}
}

// TestPingPropagatesOtherErrors covers a peer that answers something else: only
// Unimplemented counts as alive, so any other code is a real failure.
func TestPingPropagatesOtherErrors(t *testing.T) {
	p := newPipeClient(t)
	go func() { _ = answerPeer(p.peer, codes.Internal, "broken", nil, nil) }()

	if err := p.rt.Ping(context.Background()); statusCode(err) != codes.Internal {
		t.Errorf("code = %v, want Internal (err = %v)", statusCode(err), err)
	}
}

// TestCloseCancelsLiveStreams covers the teardown: every live stream is canceled,
// the table is emptied and the limit zeroed, so a later call reports Unavailable.
func TestCloseCancelsLiveStreams(t *testing.T) {
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	ch := newChannel(local)
	c := &client{Options: *builtInOptions(), SendCloser: ch, streams: make(map[uint32]*clientStream)}
	s, err := c.createStream(context.Background())
	if err != nil {
		t.Fatalf("createStream: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-s.Context().Done():
	default:
		t.Error("Close left a live stream uncanceled")
	}
	if got := c.getStream(s.id); got != nil {
		t.Errorf("getStream(%d) = %v, want nil after Close", s.id, got)
	}
	if _, err := c.createStream(context.Background()); statusCode(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable after Close (err = %v)", statusCode(err), err)
	}
}

// TestCloseIsIdempotent covers the once guard: a second Close is a no-op and
// reports no error.
func TestCloseIsIdempotent(t *testing.T) {
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	c := &client{Options: *builtInOptions(), SendCloser: newChannel(local), streams: make(map[uint32]*clientStream)}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
}

// TestClientHandleReturnsCanceled covers the receive loop's exit: a canceled
// context ends the loop with Canceled and closes the transport on the way out.
func TestClientHandleReturnsCanceled(t *testing.T) {
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	ch := newChannel(local)
	c := &client{Options: *builtInOptions(), SendCloser: ch, streams: make(map[uint32]*clientStream)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Handle(ctx, ch); statusCode(err) != codes.Canceled {
		t.Errorf("code = %v, want Canceled (err = %v)", statusCode(err), err)
	}
}

// TestClientInterceptorDiscardsAFrameForAGoneStream covers a reply that arrives
// after its stream was deregistered: the payload goes back to the pool and the
// loop continues, so a late frame cannot desynchronise the next one.
func TestClientInterceptorDiscardsAFrameForAGoneStream(t *testing.T) {
	c := &client{Options: *builtInOptions(), streams: make(map[uint32]*clientStream)}
	payload := newCountedBuffer([]byte{0x01})
	ch := newFakeChannel(headerPayload(t, &api.CallOptions{StreamID: 99, Code: uint32(codes.OK)}), payload)
	if err := c.interceptor(context.Background(), ch, c.defaultCodec()); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if payload.frees != 1 {
		t.Errorf("payload freed %d times, want 1: the frame is discarded, not routed", payload.frees)
	}
}

// TestClientInterceptorReportsAHeaderReadError covers a connection that breaks
// before a reply header arrives: the error ends the loop.
func TestClientInterceptorReportsAHeaderReadError(t *testing.T) {
	c := &client{Options: *builtInOptions(), streams: make(map[uint32]*clientStream)}
	ch := newFakeChannel()
	ch.failRecv(status.Unavailable.Err())
	if err := c.interceptor(context.Background(), ch, c.defaultCodec()); statusCode(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable (err = %v)", statusCode(err), err)
	}
}

// TestClientInterceptorReportsAPayloadReadError covers a connection that breaks
// between a reply header and its payload: the half-read call fails the loop, and
// no frame is routed to a stream.
func TestClientInterceptorReportsAPayloadReadError(t *testing.T) {
	c := &client{Options: *builtInOptions(), streams: make(map[uint32]*clientStream)}
	ch := newFakeChannel(headerPayload(t, &api.CallOptions{StreamID: 1, Code: uint32(codes.OK)}))
	ch.failRecv(status.Unavailable.Err())
	if err := c.interceptor(context.Background(), ch, c.defaultCodec()); statusCode(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable (err = %v)", statusCode(err), err)
	}
}
