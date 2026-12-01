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
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"time"

	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/mem"
)

// defaultBuffer is a frame payload backed by the buffers pool. Free returns it
// to the pool and must be called exactly once; it is a value type, so the
// returned Buffer interface holds a copy of the slice header, not a pointer.
type defaultBuffer []byte

// Free returns the storage to the pool.
func (e defaultBuffer) Free() {
	putmbuf(e)
}

// ReadOnlyData returns the bytes as they are.
func (e defaultBuffer) ReadOnlyData() []byte {
	return e
}

// buffers is the process-wide pool every frame payload is taken from, so a
// payload is recycled instead of allocated per call. The pool tops out at its
// largest size class; a frame above that is allocated fresh.
var buffers = mem.DefaultBufferPool()

// getmbuf returns a buffer whose length is exactly size and whose capacity is
// at least that much: the pool serves the request from a size class that holds
// it and cuts the slice back to size, so only the spare capacity is rounded up.
// A pooled buffer is reused from that class; one that misses the pool is
// allocated with size as its length, so no caller ever reads past size.
func getmbuf(size int) defaultBuffer {
	// we can't use the standard New method on pool because we want to allocate
	// based on size.
	return *buffers.Get(size)
}

// putmbuf returns a buffer obtained from getmbuf to the pool.
func putmbuf(p []byte) {
	buffers.Put(&p)
}

// channel owns one net.Conn: it frames outbound messages and reads inbound
// frames. Options is embedded, so the channel also carries the codec registry,
// but nothing here uses it: marshalling belongs to the client and the server
// handlers, not to the framing layer.
type channel struct {
	Options
	net.Conn
	br *bufio.Reader
}

// newChannel wraps c with a buffered reader and applies opts on top of the
// defaults.
func newChannel(c net.Conn, opts ...Option) *channel {
	defaultOptions := DefaultOptions()
	for _, opt := range opts {
		opt(&defaultOptions)
	}
	x := &channel{
		Conn:    c,
		br:      bufio.NewReaderSize(c, min(messageLengthMax, readBufSize)),
		Options: defaultOptions,
	}
	return x
}

// Recv reads one frame: a 4-byte length header, then the payload. The stream id
// is not in the frame header; it travels inside the protobuf header frame.
//
// Only the header read arms the read deadline. The payload read shares it, so
// a slow large payload spends the rest of the same budget.
//
// The payload comes from the pool and the caller owns it: Free returns it.
// A zero-length frame returns an empty Buffer, not nil, so every call has
// something to free and no caller has to nil-check.
func (ch *channel) Recv() (Buffer, error) {
	var hrbuf [messageHeaderLength]byte // escapes: ReadFull holds it

	if err := ch.SetReadDeadline(time.Now().Add(ch.readTimeout)); err != nil {
		return nil, err
	}

	if _, err := io.ReadFull(ch.br, hrbuf[:]); err != nil {
		return nil, err
	}

	h := binary.BigEndian.Uint32(hrbuf[:])

	if h > uint32(messageLengthMax) {
		return nil, status.OutOfRange.Err()
	}

	if h > 0 {
		p := getmbuf(int(h))
		if _, err := io.ReadFull(ch.br, p); err != nil {
			p.Free()
			return nil, err
		}
		return p, nil
	}

	return &defaultBuffer{}, nil
}

// Send writes each slice as one frame: a 4-byte length header, then the bytes.
// A caller sends a call as two frames — the marshalled header and the payload —
// and both go out under one WriteTo, so the peer sees them in the order given,
// back to back.
//
// Every frame is written before Send returns: there is no pending batch and no
// timer, so the slices are free to reuse the moment the call returns — on the
// success path and on every error path. The bytes are borrowed until then.
//
// A payload above messageLengthMax is refused with OutOfRange before anything
// is written, so a rejected call leaves the connection on a frame boundary.
//
// The write deadline is armed once, before the first byte, and covers every
// frame of the call: a peer that stops reading fails the call instead of
// parking the writer.
//
// A failed write closes the connection and returns the I/O error joined with
// the Close error and codes.Unavailable. Frames already written are lost with
// it, and the read side fails at once instead of waiting out its own deadline.
func (ch *channel) Send(p ...[]byte) error {
	var bw net.Buffers
	for _, b := range p {
		if len(b) > messageLengthMax {
			return status.OutOfRange.Err()
		}
		var hwbuf [messageHeaderLength]byte // escapes into net.Buffers
		binary.BigEndian.PutUint32(hwbuf[:], uint32(len(b)))
		bw = append(bw, hwbuf[:], b)
	}

	if err := ch.SetWriteDeadline(time.Now().Add(ch.writeTimeout)); err != nil {
		return errors.Join(err, ch.Conn.Close(), status.Unavailable.Err())
	}
	if _, err := bw.WriteTo(ch.Conn); err != nil {
		return errors.Join(err, ch.Conn.Close(), status.Unavailable.Err())
	}
	return nil
}

// Close closes the connection directly, without taking a channel lock. A Send
// blocked in Write is woken by the close and reports the resulting error joined
// with codes.Unavailable; Close does not wait for that Send to return. The client
// calls it from a sync.Once after canceling every live stream, and the server
// calls it when the connection ends.
func (ch *channel) Close() error {
	return ch.Conn.Close()
}
