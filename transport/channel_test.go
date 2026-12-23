package transport

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

// memoryConn is an in-memory net.Conn with no-op deadlines.
type memoryConn struct {
	bytes.Buffer
	closed bool
}

func (c *memoryConn) Close() error                     { c.closed = true; return nil }
func (c *memoryConn) LocalAddr() net.Addr              { return testAddr("local") }
func (c *memoryConn) RemoteAddr() net.Addr             { return testAddr("remote") }
func (c *memoryConn) SetDeadline(time.Time) error      { return nil }
func (c *memoryConn) SetReadDeadline(time.Time) error  { return nil }
func (c *memoryConn) SetWriteDeadline(time.Time) error { return nil }

type testAddr string

func (a testAddr) Network() string { return "memory" }
func (a testAddr) String() string  { return string(a) }

// faultConn is a memoryConn whose deadline setters and writes can be made to
// fail, so the channel's error paths are reachable without a real socket.
type faultConn struct {
	memoryConn
	readDeadlineErr  error
	writeDeadlineErr error
	writeErr         error
}

func (c *faultConn) SetReadDeadline(time.Time) error  { return c.readDeadlineErr }
func (c *faultConn) SetWriteDeadline(time.Time) error { return c.writeDeadlineErr }

func (c *faultConn) Write(p []byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return c.memoryConn.Write(p)
}

func TestChannelRoundTripsFrames(t *testing.T) {
	conn := &memoryConn{}
	ch := newChannel(conn)
	if err := ch.Send([]byte("header"), []byte{}, []byte("payload")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	for i, want := range []string{"header", "", "payload"} {
		buffer, err := ch.Recv()
		if err != nil {
			t.Fatalf("Recv frame %d: %v", i, err)
		}
		if buffer == nil || string(buffer.ReadOnlyData()) != want {
			t.Errorf("frame %d = %q, want %q", i, buffer.ReadOnlyData(), want)
		}
		buffer.Free()
	}
}

func TestChannelRejectsOversizedFrames(t *testing.T) {
	t.Run("send", func(t *testing.T) {
		conn := &memoryConn{}
		err := newChannel(conn).Send(make([]byte, messageLengthMax+1))
		if status.Code(err) != codes.OutOfRange {
			t.Errorf("Send code = %v, want OutOfRange", status.Code(err))
		}
		if conn.Len() != 0 {
			t.Errorf("Send wrote %d bytes before rejection", conn.Len())
		}
	})
	t.Run("recv", func(t *testing.T) {
		conn := &memoryConn{}
		var header [messageHeaderLength]byte
		binary.BigEndian.PutUint32(header[:], uint32(messageLengthMax+1))
		_, _ = conn.Write(header[:])
		buffer, err := newChannel(conn).Recv()
		if buffer != nil {
			buffer.Free()
			t.Error("Recv returned an oversized buffer")
		}
		if status.Code(err) != codes.OutOfRange {
			t.Errorf("Recv code = %v, want OutOfRange", status.Code(err))
		}
	})
}

func TestChannelReportsDeadlineAndWriteFailures(t *testing.T) {
	boom := errors.New("boom")
	t.Run("read deadline", func(t *testing.T) {
		if _, err := newChannel(&faultConn{readDeadlineErr: boom}).Recv(); !errors.Is(err, boom) {
			t.Errorf("Recv error = %v, want the deadline failure", err)
		}
	})
	t.Run("write deadline", func(t *testing.T) {
		err := newChannel(&faultConn{writeDeadlineErr: boom}).Send([]byte("frame"))
		if !errors.Is(err, boom) || !errors.Is(err, status.Unavailable.Err()) {
			t.Errorf("Send error = %v, want the deadline failure joined with Unavailable", err)
		}
	})
	t.Run("write", func(t *testing.T) {
		err := newChannel(&faultConn{writeErr: boom}).Send([]byte("frame"))
		if !errors.Is(err, boom) || !errors.Is(err, status.Unavailable.Err()) {
			t.Errorf("Send error = %v, want the write failure joined with Unavailable", err)
		}
	})
}

func TestChannelReportsTruncatedPayload(t *testing.T) {
	conn := &memoryConn{}
	var header [messageHeaderLength]byte
	binary.BigEndian.PutUint32(header[:], 10)
	_, _ = conn.Write(header[:])
	_, _ = conn.Write([]byte("abc"))
	buffer, err := newChannel(conn).Recv()
	if buffer != nil {
		buffer.Free()
		t.Error("Recv returned a truncated payload")
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Recv error = %v, want UnexpectedEOF", err)
	}
}

func TestEmptyBufferFreeKeepsItsBytes(t *testing.T) {
	var e emptyBuffer = []byte("frame")
	e.Free()
	if string(e.ReadOnlyData()) != "frame" {
		t.Errorf("ReadOnlyData = %q, want frame", e.ReadOnlyData())
	}
}
