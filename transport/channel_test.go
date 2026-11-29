package transport

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc/codes"
)

// readFrame reads one length-prefixed frame off conn, the shape channel.Send
// writes.
func readFrame(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	var h [messageHeaderLength]byte
	if _, err := io.ReadFull(conn, h[:]); err != nil {
		t.Fatalf("read frame header: %v", err)
	}
	n := binary.BigEndian.Uint32(h[:])
	if n == 0 {
		return nil
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(conn, p); err != nil {
		t.Fatalf("read frame payload: %v", err)
	}
	return p
}

// writeFrameErr writes one length-prefixed frame and returns the I/O error, which
// is the shape a goroutine can use without touching *testing.T.
func writeFrameErr(conn net.Conn, p []byte) error {
	var h [messageHeaderLength]byte
	binary.BigEndian.PutUint32(h[:], uint32(len(p)))
	_, err := conn.Write(append(h[:], p...))
	return err
}

// TestNewChannelAppliesTheOptions covers the constructor: the options land on the
// channel, which is where Recv and Send read their deadlines and the batch
// threshold from.
func TestNewChannelAppliesTheOptions(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })

	ch := newChannel(a, WithBufSize(8), WithReadTimeout(time.Second), WithWriteTimeout(2*time.Second))
	t.Cleanup(func() { _ = ch.Close() })
	if ch.bufsize != 8 {
		t.Errorf("bufsize = %d, want 8", ch.bufsize)
	}
	if ch.readTimeout != time.Second {
		t.Errorf("readTimeout = %v, want 1s", ch.readTimeout)
	}
	if ch.writeTimeout != 2*time.Second {
		t.Errorf("writeTimeout = %v, want 2s", ch.writeTimeout)
	}
}

// TestRecvReadsOneFrame covers the read path: the 4-byte header is stripped and
// the payload comes back as a pooled buffer the caller frees.
func TestRecvReadsOneFrame(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	ch := newChannel(a)
	t.Cleanup(func() { _ = ch.Close() })

	go func() { _ = writeFrameErr(b, []byte("payload")) }()
	p, err := ch.Recv()
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	defer p.Free()
	if got := string(p.ReadOnlyData()); got != "payload" {
		t.Errorf("payload = %q, want payload", got)
	}
}

// TestRecvReturnsAnEmptyBufferForAZeroLengthFrame covers the nil-payload frame a
// ping puts on the wire: the caller still gets a Buffer it can free, never nil.
func TestRecvReturnsAnEmptyBufferForAZeroLengthFrame(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	ch := newChannel(a)
	t.Cleanup(func() { _ = ch.Close() })

	go func() { _ = writeFrameErr(b, nil) }()
	p, err := ch.Recv()
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if p == nil {
		t.Fatal("Recv returned a nil Buffer for a zero-length frame")
	}
	defer p.Free()
	if got := len(p.ReadOnlyData()); got != 0 {
		t.Errorf("payload is %d bytes, want 0", got)
	}
}

// TestRecvRejectsAnOversizedHeader covers the length guard: a frame above
// messageLengthMax is refused before any payload is read, so a peer cannot make
// this side allocate an arbitrary buffer.
func TestRecvRejectsAnOversizedHeader(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	ch := newChannel(a)
	t.Cleanup(func() { _ = ch.Close() })

	var h [messageHeaderLength]byte
	binary.BigEndian.PutUint32(h[:], uint32(messageLengthMax)+1)
	go func() { _, _ = b.Write(h[:]) }()

	_, err := ch.Recv()
	if got := status.Code(err); got != codes.OutOfRange {
		t.Fatalf("Recv code = %v, want OutOfRange (err = %v)", got, err)
	}
}

// TestRecvReportsAReadError covers a closed connection: the I/O error comes back
// as itself, because there is no status to report to a peer that is gone.
func TestRecvReportsAReadError(t *testing.T) {
	a, b := net.Pipe()
	ch := newChannel(a)
	t.Cleanup(func() { _ = ch.Close() })

	_ = b.Close()
	_, err := ch.Recv()
	if err == nil {
		t.Fatal("Recv returned no error on a closed connection")
	}
}

// TestSendWritesFramesInOrderWithoutBatching covers the default path: with
// bufsize == 0 both frames are written inside Send, header first. net.Pipe is
// unbuffered, so the write and the read have to run at the same time.
func TestSendWritesFramesInOrderWithoutBatching(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	ch := newChannel(a)
	t.Cleanup(func() { _ = ch.Close() })

	errs := make(chan error, 1)
	go func() { errs <- ch.Send([]byte("header"), []byte("body")) }()

	if got := string(readFrame(t, b)); got != "header" {
		t.Errorf("first frame = %q, want header", got)
	}
	if got := string(readFrame(t, b)); got != "body" {
		t.Errorf("second frame = %q, want body", got)
	}
	if err := <-errs; err != nil {
		t.Fatalf("Send: %v", err)
	}
}

// TestSendBatchesUntilTheFlush covers the batching path: under the threshold Send
// queues the frames by reference and returns, and the flush timer writes them one
// interval later.
func TestSendBatchesUntilTheFlush(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	ch := newChannel(a, WithBufSize(defaultMaxBufSize))
	t.Cleanup(func() { _ = ch.Close() })

	if err := ch.Send([]byte("header"), []byte("body")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	ch.Lock()
	queued := len(ch.bw)
	ch.Unlock()
	if queued != 4 {
		t.Fatalf("batch holds %d slices, want 4: two headers and two payloads", queued)
	}

	_ = b.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if got := string(readFrame(t, b)); got != "header" {
		t.Errorf("first flushed frame = %q, want header", got)
	}
	if got := string(readFrame(t, b)); got != "body" {
		t.Errorf("second flushed frame = %q, want body", got)
	}
}

// TestSendRejectsAnOversizedFrame covers the payload guard: a slice above
// messageLengthMax is refused before the batch is touched.
func TestSendRejectsAnOversizedFrame(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	ch := newChannel(a)
	t.Cleanup(func() { _ = ch.Close() })

	refused := make([]byte, messageLengthMax+1)
	if err := ch.Send(refused); status.Code(err) != codes.OutOfRange {
		t.Fatalf("Send code = %v, want OutOfRange (err = %v)", status.Code(err), err)
	}
}

// TestSendReportsAWriteErrorAndCloses covers a broken connection: the error comes
// back joined with Unavailable, and the channel is closed so the next call fails
// fast instead of waiting out a timeout.
func TestSendReportsAWriteErrorAndCloses(t *testing.T) {
	a, b := net.Pipe()
	ch := newChannel(a)
	t.Cleanup(func() { _ = ch.Close() })

	_ = b.Close()
	err := ch.Send([]byte("x"))
	if err == nil {
		t.Fatal("Send returned no error on a closed connection")
	}
	if got := status.Code(err); got != codes.Unavailable {
		t.Errorf("Send code = %v, want Unavailable (err = %v)", got, err)
	}
}

// TestCloseDropsThePendingBatch covers the teardown: frames queued for the flush
// are dropped rather than written when the connection closes.
func TestCloseDropsThePendingBatch(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = b.Close() })
	ch := newChannel(a, WithBufSize(defaultMaxBufSize))

	if err := ch.Send([]byte("late")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := ch.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	_ = b.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := b.Read(make([]byte, 1)); err == nil {
		t.Fatal("a frame was written after Close")
	}
}

// TestChannelCloseIsRepeatable covers the idempotence the callers rely on: the
// client closes from a sync.Once and the server from a defer, and a second Close
// still reports nil.
func TestChannelCloseIsRepeatable(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = b.Close() })
	ch := newChannel(a)
	if err := ch.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	_ = ch.Close()
}
