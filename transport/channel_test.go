package transport

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

// writeFrame writes one raw frame on conn: the 4-byte length and the payload.
// It returns the write error instead of failing the test, so a caller may run it
// from a goroutine.
func writeFrame(conn net.Conn, payload []byte) error {
	var h [messageHeaderLength]byte
	binary.BigEndian.PutUint32(h[:], uint32(len(payload)))
	_, err := conn.Write(append(h[:], payload...))
	return err
}

// readFrame reads one raw frame off conn.
func readFrame(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	var h [messageHeaderLength]byte
	if _, err := io.ReadFull(conn, h[:]); err != nil {
		t.Fatalf("read header: %v", err)
	}
	payload := make([]byte, binary.BigEndian.Uint32(h[:]))
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatalf("read payload: %v", err)
	}
	return payload
}

// TestRecvReadsOneFrame covers the receive framing: a length header and its
// payload come back as one Buffer.
func TestRecvReadsOneFrame(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	ch := newChannel(a)

	go func() { _ = writeFrame(b, []byte("hello")) }()
	buf, err := ch.Recv()
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	defer buf.Free()
	if got := string(buf.ReadOnlyData()); got != "hello" {
		t.Errorf("payload = %q, want hello", got)
	}
}

// TestRecvReturnsANonNilEmptyBuffer covers the zero-length frame: the caller
// still gets something to free, never nil.
func TestRecvReturnsANonNilEmptyBuffer(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	ch := newChannel(a)

	go func() { _ = writeFrame(b, nil) }()
	buf, err := ch.Recv()
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if buf == nil {
		t.Fatal("Recv returned a nil buffer for an empty frame")
	}
	if got := len(buf.ReadOnlyData()); got != 0 {
		t.Errorf("payload length = %d, want 0", got)
	}
	buf.Free()
}

// TestRecvRejectsAnOversizeFrame covers the inbound cap: the reader refuses the
// length before allocating the payload.
func TestRecvRejectsAnOversizeFrame(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	ch := newChannel(a)

	var h [messageHeaderLength]byte
	binary.BigEndian.PutUint32(h[:], uint32(messageLengthMax)+1)
	go func() { _, _ = b.Write(h[:]) }()

	_, err := ch.Recv()
	if status.Code(err) != codes.OutOfRange {
		t.Errorf("code = %v, want OutOfRange", status.Code(err))
	}
}

// TestRecvReportsATruncatedFrame covers a header whose payload never arrives:
// the error comes back and the partial read is not handed out.
func TestRecvReportsATruncatedFrame(t *testing.T) {
	a, b := net.Pipe()
	ch := newChannel(a)

	var h [messageHeaderLength]byte
	binary.BigEndian.PutUint32(h[:], 8)
	go func() {
		_, _ = b.Write(h[:])
		_ = b.Close()
	}()

	if _, err := ch.Recv(); !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		t.Errorf("err = %v, want EOF or unexpected EOF", err)
	}
	_ = a.Close()
}

// TestRecvArmsTheReadDeadline covers the idle-connection cap: a peer that never
// writes makes Recv fail with the deadline error.
func TestRecvArmsTheReadDeadline(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	ch := newChannel(a, WithReadTimeout(20*time.Millisecond))

	start := time.Now()
	_, err := ch.Recv()
	if err == nil {
		t.Fatal("Recv succeeded without a frame")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Recv waited %s, want a deadline near 20ms", elapsed)
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Errorf("err = %v, want a timeout", err)
	}
}

// TestSendWritesEachSliceAsAFrame covers the send framing: two slices become
// two frames in the order given.
func TestSendWritesEachSliceAsAFrame(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	ch := newChannel(a)

	sent := make(chan error, 1)
	go func() { sent <- ch.Send([]byte("header"), []byte("body")) }()
	if got := string(readFrame(t, b)); got != "header" {
		t.Errorf("first frame = %q, want header", got)
	}
	if got := string(readFrame(t, b)); got != "body" {
		t.Errorf("second frame = %q, want body", got)
	}
	if err := <-sent; err != nil {
		t.Errorf("Send: %v", err)
	}
}

// TestSendRejectsAnOversizePayload covers the outbound cap: the rejection happens
// before the deadline is armed or any byte is written.
func TestSendRejectsAnOversizePayload(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	ch := newChannel(a, WithWriteTimeout(20*time.Millisecond))

	payload := make([]byte, messageLengthMax+1)
	if err := ch.Send(payload); status.Code(err) != codes.OutOfRange {
		t.Errorf("code = %v, want OutOfRange", status.Code(err))
	}

	_ = b.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if _, err := b.Read(make([]byte, 1)); err == nil {
		t.Error("peer read a byte after Send refused the payload")
	}
}

// TestSendReportsATimedOutWrite covers the write deadline: a peer that stops
// reading fails the call, closes the connection and reports Unavailable.
func TestSendReportsATimedOutWrite(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	ch := newChannel(a, WithWriteTimeout(20*time.Millisecond))

	payload := make([]byte, 64*1024)
	err := ch.Send(payload)
	if err == nil {
		t.Fatal("Send succeeded with no reader")
	}
	if status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable", status.Code(err))
	}

	_ = b.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if _, err := b.Read(make([]byte, 1)); err == nil {
		t.Error("the peer still read from the connection after the failed Send")
	}
}

// TestCloseClosesTheConnection covers the direct close.
func TestCloseClosesTheConnection(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	ch := newChannel(a)

	if err := ch.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_ = b.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if _, err := b.Read(make([]byte, 1)); err == nil {
		t.Error("the peer still read after Close")
	}
}

// TestNewChannelUsesTheConfiguredBuffers covers the reader size and the option
// fields newChannel installs.
func TestNewChannelUsesTheConfiguredBuffers(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	ch := newChannel(a, WithReadTimeout(time.Second), WithWriteTimeout(2*time.Second))

	if got, want := ch.br.Size(), min(messageLengthMax, readBufSize); got != want {
		t.Errorf("reader size = %d, want %d", got, want)
	}
	if ch.readTimeout != time.Second || ch.writeTimeout != 2*time.Second {
		t.Errorf("timeouts = (%s, %s), want (1s, 2s)", ch.readTimeout, ch.writeTimeout)
	}
}
