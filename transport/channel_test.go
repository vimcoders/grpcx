package transport

import (
	"bytes"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc/codes"
)

// writeProbeConn reports when the connection enters Write, so a test can close
// the connection while that write is blocked rather than relying on a sleep.
type writeProbeConn struct {
	net.Conn
	entered chan struct{}
	once    sync.Once
}

// Write signals the first entry, then delegates to the underlying connection.
func (c *writeProbeConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.entered) })
	return c.Conn.Write(p)
}

// TestNewChannelAppliesTheOptions covers the wrapper: options land on the
// channel's embedded Options, so the deadline it arms comes from them.
func TestNewChannelAppliesTheOptions(t *testing.T) {
	caller, _ := tcpPair(t, WithReadTimeout(50*time.Millisecond), WithWriteTimeout(20*time.Millisecond))

	if got := caller.readTimeout; got != 50*time.Millisecond {
		t.Errorf("readTimeout = %v, want 50ms", got)
	}
	if got := caller.writeTimeout; got != 20*time.Millisecond {
		t.Errorf("writeTimeout = %v, want 20ms", got)
	}
}

// TestSendWritesEachSliceAsOneFrame covers the framing: every argument becomes a
// length-prefixed frame of its own, in the order given, so the peer reads the
// header and the payload back as two frames.
func TestSendWritesEachSliceAsOneFrame(t *testing.T) {
	caller, peer := tcpPair(t)
	if err := caller.Send([]byte("header"), []byte("payload")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := string(readFrame(t, peer)); got != "header" {
		t.Errorf("first frame = %q, want header", got)
	}
	if got := string(readFrame(t, peer)); got != "payload" {
		t.Errorf("second frame = %q, want payload", got)
	}
}

// TestSendWritesAFrameForAnEmptySlice covers the zero-length frame: the header
// still goes out, and Recv answers with an empty Buffer rather than nil.
func TestSendWritesAFrameForAnEmptySlice(t *testing.T) {
	caller, peer := tcpPair(t)
	if err := caller.Send([]byte{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	b, err := peer.Recv()
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if b == nil {
		t.Fatal("Recv returned nil for a zero-length frame")
	}
	if len(b.ReadOnlyData()) != 0 {
		t.Errorf("payload = %q, want empty", b.ReadOnlyData())
	}
	b.Free()
}

// TestRecvPreservesLargePayloads covers a payload that spans several read-ahead
// buffers: the reader has to keep reading past its bufio window, and the bytes
// come back whole.
func TestRecvPreservesLargePayloads(t *testing.T) {
	caller, peer := tcpPair(t)
	payload := bytes.Repeat([]byte("0123456789"), 8*1024) // 80KB, above readBufSize

	if err := caller.Send(payload); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := readFrame(t, peer); !bytes.Equal(got, payload) {
		t.Errorf("payload = %d bytes, want the %d sent", len(got), len(payload))
	}
}

// TestRecvRejectsAFrameAboveTheLimit covers the length guard: a frame header
// announcing more than messageLengthMax fails before the payload is allocated,
// so a hostile peer cannot make the reader reserve the space.
func TestRecvRejectsAFrameAboveTheLimit(t *testing.T) {
	caller, peer := tcpPair(t)

	// A header of its own, written straight to the connection: Send would refuse
	// the payload, and the point here is the reader's guard.
	hdr := []byte{0x00, 0x50, 0x00, 0x01} // 5 MB + 1
	if _, err := peer.Conn.Write(hdr); err != nil {
		t.Fatalf("write a bare frame header: %v", err)
	}
	_, err := caller.Recv()
	if err == nil {
		t.Fatal("Recv accepted a frame above the limit")
	}
	if code := status.Code(err); code != codes.OutOfRange {
		t.Fatalf("Recv error code = %v, want OutOfRange", code)
	}
}

// TestSendRefusesAPayloadAboveTheFrameLimit covers the write side of the same
// limit, and that a refused call writes nothing: the next frame the peer reads
// is the one sent after the refusal.
func TestSendRefusesAPayloadAboveTheFrameLimit(t *testing.T) {
	caller, peer := tcpPair(t)
	big := make([]byte, messageLengthMax+1)

	err := caller.Send(big)
	if err == nil {
		t.Fatal("Send accepted a payload above the limit")
	}
	if code := status.Code(err); code != codes.OutOfRange {
		t.Fatalf("Send error code = %v, want OutOfRange", code)
	}
	if err := caller.Send([]byte("after")); err != nil {
		t.Fatalf("Send after a refusal: %v", err)
	}
	if got := string(readFrame(t, peer)); got != "after" {
		t.Errorf("first frame = %q, want after", got)
	}
}

// TestSendClosesTheConnectionOnAWriteFailure covers the failure path: the write
// error is joined with codes.Unavailable, the connection is closed, and every
// later Send reports the closed connection instead of trying again.
func TestSendClosesTheConnectionOnAWriteFailure(t *testing.T) {
	caller, peer := pipePair(t)
	if err := peer.Conn.Close(); err != nil {
		t.Fatalf("close the peer: %v", err)
	}

	err := caller.Send([]byte("payload"))
	if err == nil {
		t.Fatal("Send succeeded on a closed connection")
	}
	if code := status.Code(err); code != codes.Unavailable {
		t.Errorf("Send error code = %v, want Unavailable", code)
	}

	if err := caller.Send([]byte("payload")); err == nil {
		t.Fatal("Send succeeded after the connection was closed")
	}
}

// TestCloseClosesTheConnection covers teardown: after Close the connection is
// gone, and a Send on it fails rather than writing into a dead socket.
func TestCloseClosesTheConnection(t *testing.T) {
	caller, _ := tcpPair(t)
	if err := caller.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := caller.Send([]byte("payload")); err == nil {
		t.Fatal("Send succeeded after Close")
	}
}

// TestCloseInterruptsAnInFlightSend covers lock-free teardown: Close does not
// wait for a blocked Send, and closing the connection wakes that Send with
// codes.Unavailable instead of leaving it parked until the write deadline.
func TestCloseInterruptsAnInFlightSend(t *testing.T) {
	conn, peer := net.Pipe()
	probe := &writeProbeConn{Conn: conn, entered: make(chan struct{})}
	caller := newChannel(probe, WithWriteTimeout(time.Second))
	t.Cleanup(func() {
		_ = caller.Close()
		_ = peer.Close()
	})

	sent := make(chan error, 1)
	go func() { sent <- caller.Send([]byte("payload")) }()

	select {
	case <-probe.entered:
	case <-time.After(time.Second):
		t.Fatal("Send never entered Write")
	}
	if err := caller.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	select {
	case err := <-sent:
		if err == nil {
			t.Fatal("Send succeeded after Close interrupted its write")
		}
		if code := status.Code(err); code != codes.Unavailable {
			t.Errorf("Send error code = %v, want Unavailable", code)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not wake the blocked Send")
	}
}

// TestSendKeepsTheDeadlineOfTheCall covers the deadline arm: a peer that never
// reads makes the write time out, and the call reports it instead of blocking
// forever.
func TestSendKeepsTheDeadlineOfTheCall(t *testing.T) {
	caller, peer := pipePair(t)
	caller.writeTimeout = 50 * time.Millisecond
	// Nothing reads the pipe, so the write can only complete if the deadline fails
	// it. 1MB does not fit the pipe's internal buffer.
	big := bytes.Repeat([]byte("x"), 1<<20)

	start := time.Now()
	err := caller.Send(big)
	if err == nil {
		t.Fatal("Send completed on an unread pipe")
	}
	if elapsed := time.Since(start); elapsed < 10*time.Millisecond {
		t.Errorf("Send failed after %v, want the write deadline to expire", elapsed)
	}
	var netErr interface{ Timeout() bool }
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Errorf("Send error = %v, want a write timeout in the chain", err)
	}

	_ = peer.Close()
}

// TestRecvReportsAClosedConnection covers the read side of a broken connection:
// the close is reported as an error, not as an empty frame.
func TestRecvReportsAClosedConnection(t *testing.T) {
	caller, peer := tcpPair(t)
	if err := peer.Close(); err != nil {
		t.Fatalf("Close the peer: %v", err)
	}
	// Closing the peer does not close this end; closing the connection here is
	// what makes the read fail immediately instead of waiting out its deadline.
	if err := caller.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := caller.Recv(); err == nil {
		t.Fatal("Recv succeeded on a closed connection")
	}
}
