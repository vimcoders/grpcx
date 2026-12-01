package transport

import (
	"net"
	"testing"

	"github.com/vimcoders/grpcx/generated/api"

	"google.golang.org/protobuf/proto"
)

// countingBuffer is a Buffer that records how many times Free was called, so a
// test can prove a frame was handed back exactly once.
type countingBuffer struct {
	data  []byte
	freed int
}

// Free counts the call.
func (b *countingBuffer) Free() {
	b.freed++
}

// ReadOnlyData returns the bytes the buffer was built with.
func (b *countingBuffer) ReadOnlyData() []byte {
	return b.data
}

// headerBytes returns opt encoded as a header frame payload. A header is always
// protobuf, so the test side encodes it with proto directly rather than through
// the channel's codec.
func headerBytes(t *testing.T, opt *api.CallOptions) []byte {
	t.Helper()
	b, err := proto.Marshal(opt)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	return b
}

// readHeader reads one frame off recv and decodes it as a call header.
func readHeader(t *testing.T, recv Recver) *api.CallOptions {
	t.Helper()
	b, err := recv.Recv()
	if err != nil {
		t.Fatalf("read header frame: %v", err)
	}
	defer b.Free()
	var opt api.CallOptions
	if err := proto.Unmarshal(b.ReadOnlyData(), &opt); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	return &opt
}

// readFrame reads one frame off recv and returns its bytes, so a test can compare
// the payload without keeping the pooled buffer alive.
func readFrame(t *testing.T, recv Recver) []byte {
	t.Helper()
	b, err := recv.Recv()
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	defer b.Free()
	return append([]byte(nil), b.ReadOnlyData()...)
}

// tcpPair returns two channels over one loopback TCP connection: caller is the
// side a test drives, peer the side it talks to. TCP buffers the writes, so a
// test can send on one side and read on the other from the same goroutine.
func tcpPair(t *testing.T, opts ...Option) (caller, peer *channel) {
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

	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	s := <-accepted
	if s == nil {
		t.Fatalf("accept the peer: %v", err)
	}
	caller, peer = newChannel(c, opts...), newChannel(s, opts...)
	t.Cleanup(func() {
		_ = caller.Close()
		_ = peer.Close()
	})
	return caller, peer
}

// pipePair returns two channels over a net.Pipe, which is unbuffered: a write
// only completes once the other side reads. Both ends must therefore be driven
// concurrently.
func pipePair(t *testing.T) (a, b *channel) {
	t.Helper()
	ca, cb := net.Pipe()
	a, b = newChannel(ca), newChannel(cb)
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	return a, b
}
