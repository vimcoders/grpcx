package transport

import (
	"bytes"
	"encoding/binary"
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
