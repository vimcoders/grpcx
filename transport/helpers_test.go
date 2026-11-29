package transport

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// countingBuffer is a Buffer with a free counter, so a test can prove that the
// frame it handed out came back to the pool exactly once.
type countingBuffer struct {
	b     []byte
	frees atomic.Int32
}

// Free counts the call instead of returning the bytes to the pool.
func (c *countingBuffer) Free() {
	c.frees.Add(1)
}

// ReadOnlyData returns the bytes as they are.
func (c *countingBuffer) ReadOnlyData() []byte {
	return c.b
}

// freeCount is how many times Free ran.
func (c *countingBuffer) freeCount() int {
	return int(c.frees.Load())
}

// countingPayload wraps b in a Buffer whose frees the test can read back.
func countingPayload(b []byte) *countingBuffer {
	return &countingBuffer{b: b}
}

// pooledPayload returns b as a pool-backed defaultBuffer, the shape channel.Recv
// hands out on a non-empty frame.
func pooledPayload(b []byte) defaultBuffer {
	return defaultBuffer(b)
}

// mustMarshal encodes m with the built-in proto codec and fails the test if it
// cannot.
func mustMarshal(t *testing.T, m any) []byte {
	t.Helper()
	b, err := encoding.Marshal(m)
	if err != nil {
		t.Fatalf("marshal %T: %v", m, err)
	}
	return b
}

// fakeRecver serves the queued frames in order, so a test can drive the read
// side of a call without a socket. An empty queue reads as a zero-length frame,
// which is what a peer sends for a nil payload.
type fakeRecver struct {
	frames []Buffer
	err    error
}

// Recv pops the next queued frame.
func (f *fakeRecver) Recv() (Buffer, error) {
	if f.err != nil {
		return nil, f.err
	}
	if len(f.frames) == 0 {
		return emptyBuffer(nil), nil
	}
	b := f.frames[0]
	f.frames = f.frames[1:]
	return b, nil
}

// remaining is how many frames are still queued, which is how a test checks that
// a handler consumed exactly one request.
func (f *fakeRecver) remaining() int {
	return len(f.frames)
}

// fakeSender records every frame it is handed, so a test can assert the wire
// shape of one message: header frame first, payload frame second.
type fakeSender struct {
	mu     sync.Mutex
	frames [][]byte
	err    error
	closes int
}

// Send copies the frames into the log. It refuses before copying when err is
// set, the way a broken connection fails the whole write.
func (f *fakeSender) Send(p ...[]byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	for _, b := range p {
		f.frames = append(f.frames, append([]byte(nil), b...))
	}
	return nil
}

// Close counts the calls, so a test can prove a handler does not close the
// connection it was handed.
func (f *fakeSender) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	return nil
}

// sent returns a copy of the frame log.
func (f *fakeSender) sent() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte{}, f.frames...)
}

// fakeChannel is one connection seen as both ends of the framing: the server
// handlers take a Channel, and the tests drive it from a queue on the read side
// and a log on the write side.
type fakeChannel struct {
	recver fakeRecver
	sender fakeSender
}

// Send implements Sender.
func (f *fakeChannel) Send(p ...[]byte) error {
	return f.sender.Send(p...)
}

// Recv implements Recver.
func (f *fakeChannel) Recv() (Buffer, error) {
	return f.recver.Recv()
}

// sent returns the frames written through the channel.
func (f *fakeChannel) sent() [][]byte {
	return f.sender.sent()
}

// echoImpl answers Echo by appending "!", which makes a reply distinguishable
// from its request.
type echoImpl struct {
	api.UnimplementedEchoServiceServer
}

// Echo implements api.EchoServiceServer.
func (e *echoImpl) Echo(_ context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
	return &api.EchoResponse{Message: req.Message + "!"}, nil
}

// fixedCodec is a codec that returns fixed bytes and can be told to fail, so a
// test can reach the error branches of the wrappers and the sender.
type fixedCodec struct {
	out []byte
	err error
}

// Name implements encoding.Codec; it is the content-subtype a header names to
// select this entry.
func (c fixedCodec) Name() string {
	return "fixed"
}

// Marshal implements encoding.Codec.
func (c fixedCodec) Marshal(any) ([]byte, error) {
	if c.err != nil {
		return nil, c.err
	}
	return c.out, nil
}

// Unmarshal implements encoding.Codec.
func (c fixedCodec) Unmarshal([]byte, any) error {
	return c.err
}

// protoCodec returns the built-in codec of package encoding, which the transport
// uses for the call header and for proto bodies while batching is off.
func protoCodec() encoding.Codec {
	return encoding.GetCodec(encoding.Name)
}

// headerFrame is a request header ready to be read by fakeRecver. A header that
// names no content-subtype gets the built-in one, which is what client.Invoke
// puts on the wire; a test that wants a miss sets it to something else.
func headerFrame(t *testing.T, opts *api.CallOptions) Buffer {
	t.Helper()
	if opts.Encoding == "" {
		opts.Encoding = encoding.Name
	}
	return pooledPayload(mustMarshal(t, opts))
}

// payloadFrame is a message body ready to be read by fakeRecver.
func payloadFrame(t *testing.T, m any) Buffer {
	t.Helper()
	return pooledPayload(mustMarshal(t, m))
}

// newTestClient builds a client on conn and starts its receive loop, so a call
// can be made against a hand-written server end.
func newTestClient(t *testing.T, conn net.Conn, opts ...Option) *client {
	t.Helper()
	ch := newChannel(conn, opts...)
	o := DefaultOptions()
	for _, v := range opts {
		v(&o)
	}
	// Mirror DialContext: the built-in entry is appended after every option has
	// run, so its shape follows the final batching threshold.
	o.registeredCodecs = append(o.registeredCodecs, o.generateDefaultCodec())
	c := &client{
		SendCloser: ch,
		Options:    o,
		streams:    make(map[uint32]*clientStream),
	}
	ctx, stop := context.WithCancel(context.Background())
	go func() { _ = c.Handle(ctx, ch) }()
	t.Cleanup(func() {
		stop()
		_ = c.Close()
	})
	return c
}

// startPipeServer serves one net.Pipe connection through ServerOptions.Handle
// and dials a client to the other end. handleErr receives what Handle returns
// once the connection ends.
func startPipeServer(t *testing.T, opts ...ServerOption) (cli *client, cancel context.CancelFunc, handleErr <-chan error) {
	t.Helper()
	cliConn, srvConn := net.Pipe()
	so := DefaultServerOptions(opts...)
	ctx, stop := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() { errs <- so.Handle(ctx, srvConn) }()
	cli = newTestClient(t, cliConn)
	t.Cleanup(stop)
	return cli, stop, errs
}

// echoService registers the generated Echo service, the shape a real service
// descriptor arrives in.
func echoService(impl api.EchoServiceServer) ServerOption {
	return RegisterService(&api.EchoService_ServiceDesc, impl)
}

// serverOptions builds a ServerOptions with every option applied.
func serverOptions(opts ...ServerOption) ServerOptions {
	return DefaultServerOptions(opts...)
}

// newStreamUnderTest builds a clientStream over a sender, with a cancellable
// context and a counter for its deregistrations.
func newStreamUnderTest(sender SendCloser) (*clientStream, *atomic.Int32) {
	ctx, cancel := context.WithCancel(context.Background())
	var deleted atomic.Int32
	s := &clientStream{
		ctx:    ctx,
		id:     7,
		c:      make(chan *reply, 1),
		cancel: cancel,
		deleteStream: func(uint32) {
			deleted.Add(1)
		},
		Sender: sender,
	}
	return s, &deleted
}

// answeringSender stands in for the client connection: it reads the stream id
// off the request header and answers through respond, so Invoke and RoundTrip
// can be exercised without a socket.
type answeringSender struct {
	mu      sync.Mutex
	c       *client
	frames  [][]byte
	closes  int
	respond func(s *clientStream, header *api.CallOptions, payload []byte) error
}

// Send implements Sender.
func (a *answeringSender) Send(p ...[]byte) error {
	if len(p) != 2 {
		return io.ErrShortWrite
	}
	var header api.CallOptions
	if err := encoding.Unmarshal(p[0], &header); err != nil {
		return err
	}
	a.mu.Lock()
	a.frames = append(a.frames, append([]byte(nil), p[0]...), append([]byte(nil), p[1]...))
	a.mu.Unlock()
	s := a.c.getStream(header.StreamID)
	if s == nil {
		return status.Unavailable.Err()
	}
	if a.respond == nil {
		return nil
	}
	return a.respond(s, &header, p[1])
}

// Close implements io.Closer.
func (a *answeringSender) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closes++
	return nil
}

// sent returns the frames the client wrote.
func (a *answeringSender) sent() [][]byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([][]byte{}, a.frames...)
}

// closeCount is how many times Close ran.
func (a *answeringSender) closeCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closes
}

// newClientOnSender builds a client whose connection is an answeringSender, with
// the respond hook installed before the client is handed out.
func newClientOnSender(t *testing.T, respond func(*clientStream, *api.CallOptions, []byte) error, opts ...Option) (*client, *answeringSender) {
	t.Helper()
	o := DefaultOptions()
	for _, v := range opts {
		v(&o)
	}
	o.registeredCodecs = append(o.registeredCodecs, o.generateDefaultCodec())
	a := &answeringSender{respond: respond}
	c := &client{
		Options: o,
		streams: make(map[uint32]*clientStream),
	}
	c.SendCloser = a
	a.c = c
	t.Cleanup(func() { _ = c.Close() })
	return c, a
}

// newTestSender builds the sender a handler writes replies through, carrying the
// built-in registry entry that DialContext and DefaultServerOptions append.
func newTestSender(f SendCloser) *sender {
	o := DefaultOptions()
	o.registeredCodecs = append(o.registeredCodecs, o.generateDefaultCodec())
	return &sender{Options: o, Sender: f}
}

// replyOnSlot is the respond hook most tests want: it fills the stream's receive
// slot exactly the way clientStream.Handle does once the frame is off the wire.
func replyOnSlot(code codes.Code, desc string) func(*clientStream, *api.CallOptions, []byte) error {
	return func(s *clientStream, _ *api.CallOptions, payload []byte) error {
		s.c <- &reply{
			CallOption: WithCallOptions(&api.CallOptions{Code: uint32(code), Desc: desc}),
			Buffer:     pooledPayload(payload),
		}
		return nil
	}
}

// replyEcho answers the way the echo service does, so a call can be handed a
// failing status through the same hook.
func replyEcho(t *testing.T, code codes.Code, desc string) func(*clientStream, *api.CallOptions, []byte) error {
	t.Helper()
	return func(s *clientStream, _ *api.CallOptions, payload []byte) error {
		var req api.EchoRequest
		if err := encoding.Unmarshal(payload, &req); err != nil {
			return err
		}
		body := mustMarshal(t, &api.EchoResponse{Message: req.Message + "!"})
		s.c <- &reply{
			CallOption: WithCallOptions(&api.CallOptions{Code: uint32(code), Desc: desc}),
			Buffer:     pooledPayload(body),
		}
		return nil
	}
}

var (
	_ grpc.ClientStream = (*clientStream)(nil)
	_ SendCloser        = (*fakeSender)(nil)
	_ Channel           = (*fakeChannel)(nil)
	_ encoding.Codec    = fixedCodec{}
)

// joinPairs renders a flat metadata slice so a test can compare it in one
// expression.
func joinPairs(pairs []string) string {
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(pairs[i])
		b.WriteByte('=')
		b.WriteString(pairs[i+1])
	}
	return b.String()
}
