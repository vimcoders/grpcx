/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package transport

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// statusCode is the code err carries, or codes.OK when it carries none.
func statusCode(err error) codes.Code {
	return status.Code(err)
}

// countedBuffer is a Buffer that records how many times it was freed, so a test
// can assert the single-owner rule instead of inferring it.
type countedBuffer struct {
	data  []byte
	frees int
}

// newCountedBuffer wraps data in a buffer that starts unfreed.
func newCountedBuffer(data []byte) *countedBuffer {
	return &countedBuffer{data: data}
}

// Free records the call. The buffer stays readable, so a test can free and still
// inspect what was freed.
func (b *countedBuffer) Free() { b.frees++ }

// ReadOnlyData returns the bytes as given.
func (b *countedBuffer) ReadOnlyData() []byte { return b.data }

// mustProto marshals m or fails the test.
func mustProto(t *testing.T, m proto.Message) []byte {
	t.Helper()
	p, err := proto.Marshal(m)
	if err != nil {
		t.Fatalf("marshal %T: %v", m, err)
	}
	return p
}

// protoPayload is the frame bytes of a marshalled message.
func protoPayload(t *testing.T, m proto.Message) Buffer {
	t.Helper()
	return newCountedBuffer(mustProto(t, m))
}

// headerPayload is a marshalled call header as a frame.
func headerPayload(t *testing.T, h *api.CallOptions) Buffer {
	t.Helper()
	return newCountedBuffer(mustProto(t, h))
}

// decodeHeader unmarshals a call header out of a bare []byte frame.
func decodeHeader(t *testing.T, b []byte) *api.CallOptions {
	t.Helper()
	var h api.CallOptions
	if err := proto.Unmarshal(b, &h); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	return &h
}

// scriptedRecver hands out the scripted frames in order, then reports err. With
// no error scripted, running past the last frame reports io.EOF, which is the
// closed-pipe shape a test wants when it asserts no further read happens.
type scriptedRecver struct {
	frames []Buffer
	err    error
	reads  int
}

// Recv returns the next scripted frame.
func (r *scriptedRecver) Recv() (Buffer, error) {
	if r.reads < len(r.frames) {
		b := r.frames[r.reads]
		r.reads++
		return b, nil
	}
	if r.err != nil {
		return nil, r.err
	}
	return nil, io.EOF
}

// recordingSender records every Send call and reports the scripted error, if
// any, before recording it.
type recordingSender struct {
	sends [][][]byte
	err   error
}

// Send records the frames it was given.
func (s *recordingSender) Send(p ...[]byte) error {
	if s.err != nil {
		return s.err
	}
	cp := make([][]byte, len(p))
	copy(cp, p)
	s.sends = append(s.sends, cp)
	return nil
}

// frames returns the recorded Send calls.
func (s *recordingSender) frames() [][][]byte { return s.sends }

// fakeChannel is one connection seen from the transport: the frames a test
// scripted for Recv, and the frames Send recorded.
type fakeChannel struct {
	*recordingSender
	*scriptedRecver
}

// newFakeChannel builds a channel that answers with frames, in order.
func newFakeChannel(frames ...Buffer) *fakeChannel {
	return &fakeChannel{
		recordingSender: &recordingSender{},
		scriptedRecver:  &scriptedRecver{frames: frames},
	}
}

// failRecv makes the next Recv report err. The two embedded recorders both carry
// an err field, so the channel has to say which one it means.
func (c *fakeChannel) failRecv(err error) { c.scriptedRecver.err = err }

// sentCalls returns the frame batches Send was given. The embedded recorders each
// expose a frames selector, so the channel names the sender's one explicitly.
func (c *fakeChannel) sentCalls() [][][]byte { return c.recordingSender.frames() }

// fixedCodec is a Codec: the Buffer-facing interface the registry holds. It
// records what it encoded and returns bytes the frame pool never owns, which is
// the shape a caller-registered entry has after RegisterCodec wraps it.
type fixedCodec struct {
	name      string
	marshaled []any
	marshal   []byte
	err       error
}

// Name reports the content-subtype the registry keys this codec by.
func (c *fixedCodec) Name() string { return c.name }

// Marshal records the value and returns the scripted bytes.
func (c *fixedCodec) Marshal(v any) (Buffer, error) {
	c.marshaled = append(c.marshaled, v)
	if c.err != nil {
		return nil, c.err
	}
	return newCountedBuffer(c.marshal), nil
}

// Unmarshal reports the scripted error.
func (c *fixedCodec) Unmarshal(Buffer, any) error { return c.err }

// byteCodec is an encoding.Codec: the shape a caller hands to emptyCodec and to
// RegisterCodec, with the wire format reduced to bytes this fixture controls.
type byteCodec struct {
	name      string
	marshaled []any
	marshal   []byte
	err       error
}

// Name reports the content-subtype the entry is keyed by.
func (c *byteCodec) Name() string { return c.name }

// Marshal records the value and returns the scripted bytes.
func (c *byteCodec) Marshal(v any) ([]byte, error) {
	c.marshaled = append(c.marshaled, v)
	if c.err != nil {
		return nil, c.err
	}
	return c.marshal, nil
}

// Unmarshal reports the scripted error.
func (c *byteCodec) Unmarshal([]byte, any) error { return c.err }

// serviceDesc is a one-method service descriptor: the method name the dispatcher
// compares against the request header, and the handler it runs.
func serviceDesc(service, method string, fn grpc.MethodHandler) *grpc.ServiceDesc {
	return &grpc.ServiceDesc{
		ServiceName: service,
		Methods: []grpc.MethodDesc{
			{MethodName: method, Handler: fn},
		},
	}
}

// echoHandler answers every request with the message it decoded.
func echoHandler(_ any, _ context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
	var req api.EchoRequest
	if err := dec(&req); err != nil {
		return nil, err
	}
	return &api.EchoResponse{Message: req.Message + "!"}, nil
}

// echoService registers echoHandler under the name api.EchoService_Echo_FullMethodName
// resolves to, so a dispatch needs only that path.
func echoService() *grpc.ServiceDesc {
	return serviceDesc("api.EchoService", "Echo", echoHandler)
}

// serverOptions builds default server options with the given options applied.
func serverOptions(opts ...ServerOption) *ServerOptions {
	so := DefaultServerOptions(opts...)
	return &so
}

// builtInOptions builds client options whose registry holds the built-in entry,
// the shape DialContext produces.
func builtInOptions(opts ...Option) *Options {
	o := DefaultOptions()
	for _, v := range opts {
		v(&o)
	}
	o.registeredCodecs = append(o.registeredCodecs, o.defaultCodec())
	return &o
}

// dispatch feeds one request through the server interceptor and returns the
// channel holding the reply frames plus the error the connection would end with.
// The header codec is the one Handle builds, so the dispatch sees exactly what a
// live connection sees.
func dispatch(t *testing.T, so *ServerOptions, header *api.CallOptions, payload Buffer) (*fakeChannel, error) {
	t.Helper()
	ch := newFakeChannel(headerPayload(t, header), payload)
	return ch, so.interceptor(context.Background(), ch, so.defaultCodec())
}

// requestHeader is the header a well-formed unary call carries.
func requestHeader(method string, streamID uint32) *api.CallOptions {
	return &api.CallOptions{
		FullMethodName: method,
		StreamID:       streamID,
		EncodingName:   encoding.Name,
	}
}

// replyHeader decodes the header frame the transport wrote first and asserts the
// batch holds exactly one Send call with a header and a payload.
func replyHeader(t *testing.T, ch *fakeChannel) *api.CallOptions {
	t.Helper()
	frames := ch.sentCalls()
	if len(frames) != 1 {
		t.Fatalf("channel holds %d Send calls, want 1", len(frames))
	}
	if len(frames[0]) != 2 {
		t.Fatalf("Send wrote %d frames, want header and payload", len(frames[0]))
	}
	return decodeHeader(t, frames[0][0])
}

// readFrameRaw reads one length-prefixed frame without touching *testing.T, so a
// goroutine playing the peer can report an error instead of failing the test.
//
// net.Pipe makes a zero-length write wait for a reader, so an empty frame takes
// one extra read to release the writer's handshake. On a real connection the
// write returns at once and that read is a no-op.
func readFrameRaw(conn net.Conn) ([]byte, error) {
	var h [messageHeaderLength]byte
	if _, err := io.ReadFull(conn, h[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(h[:])
	if n == 0 {
		if _, err := conn.Read(make([]byte, 0)); err != nil {
			return nil, err
		}
		return nil, nil
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(conn, p); err != nil {
		return nil, err
	}
	return p, nil
}

// writeFrameErr and readFrame live in channel_test.go: the frame writer is one
// length-prefixed write, and the reader used here is readFrameRaw, which also
// releases a zero-length write.

// answerPeer plays the far side of one call: it reads the request header and
// payload, reports the header through seen when the caller wants it, and writes
// the reply frames the caller asked for.
func answerPeer(peer net.Conn, code codes.Code, desc string, body proto.Message, seen chan<- *api.CallOptions) error {
	hdr, err := readFrameRaw(peer)
	if err != nil {
		return err
	}
	if _, err := readFrameRaw(peer); err != nil {
		return err
	}
	var h api.CallOptions
	if err := proto.Unmarshal(hdr, &h); err != nil {
		return err
	}
	if seen != nil {
		seen <- &h
	}
	// A reply body is never empty: net.Pipe would make its zero-length write wait
	// for a reader that has already moved on.
	if body == nil {
		body = &api.EchoResponse{Message: "ok"}
	}
	rh := &api.CallOptions{Code: uint32(code), Desc: desc, StreamID: h.StreamID, EncodingName: encoding.Name}
	hp, err := proto.Marshal(rh)
	if err != nil {
		return err
	}
	if err := writeFrameErr(peer, hp); err != nil {
		return err
	}
	bp, err := proto.Marshal(body)
	if err != nil {
		return err
	}
	return writeFrameErr(peer, bp)
}

// pipeClient is a client wired to the far end of a net.Pipe, so a test can play
// the peer by reading and writing frames itself.
type pipeClient struct {
	rt   *client
	peer net.Conn
}

// newPipeClient dials a net.Pipe through newChannel and starts the receive loop
// the way DialContext does: with a context that never ends, so Close is the way
// down.
func newPipeClient(t *testing.T, opts ...Option) *pipeClient {
	t.Helper()
	local, peer := net.Pipe()
	ch := newChannel(local, opts...)
	opt := DefaultOptions()
	for _, o := range opts {
		o(&opt)
	}
	opt.registeredCodecs = append(opt.registeredCodecs, opt.defaultCodec())
	rt := &client{
		SendCloser: ch,
		Options:    opt,
		streams:    make(map[uint32]*clientStream),
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(context.Background()))
	go func() { _ = rt.Handle(ctx, ch) }()
	t.Cleanup(func() {
		cancel()
		_ = peer.Close()
		_ = rt.Close()
		_ = ch.Close()
	})
	return &pipeClient{rt: rt, peer: peer}
}

// newClientStream builds a stream the test drives by hand: a one-slot reply
// channel, a recording sender and a context the test can cancel.
func newClientStream(id uint32) (*clientStream, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	return &clientStream{
		Sender: &recordingSender{},
		ctx:    ctx,
		id:     id,
		c:      make(chan *reply, 1),
		cancel: cancel,
	}, cancel
}
