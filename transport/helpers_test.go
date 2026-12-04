package transport

import (
	"io"
	"sync"
	"testing"

	"github.com/vimcoders/grpcx/generated/api"
	"google.golang.org/protobuf/proto"
)

// testBuffer is an unpooled Buffer that records ownership handoffs.
type testBuffer struct {
	data  []byte
	freed int
}

func (b *testBuffer) Free()                { b.freed++ }
func (b *testBuffer) ReadOnlyData() []byte { return b.data }

// testMessageBuffer encodes a protobuf message into a tracked buffer.
func testMessageBuffer(t testing.TB, message proto.Message) *testBuffer {
	t.Helper()
	data, err := proto.Marshal(message)
	if err != nil {
		t.Fatalf("marshal test message: %v", err)
	}
	return &testBuffer{data: data}
}

// sliceRecver returns queued buffers in order and then its terminal error.
type sliceRecver struct {
	buffers []Buffer
	err     error
	calls   int
}

func (r *sliceRecver) Recv() (Buffer, error) {
	r.calls++
	if len(r.buffers) == 0 {
		if r.err != nil {
			return nil, r.err
		}
		return nil, io.EOF
	}
	buffer := r.buffers[0]
	r.buffers = r.buffers[1:]
	return buffer, nil
}

// recordingSender captures the latest header/payload write as independent bytes.
type recordingSender struct {
	mu     sync.Mutex
	frames [][]byte
	err    error
	onSend func()
}

func (s *recordingSender) Send(frames ...[]byte) error {
	s.mu.Lock()
	s.frames = nil
	for _, frame := range frames {
		s.frames = append(s.frames, append([]byte(nil), frame...))
	}
	s.mu.Unlock()
	if s.onSend != nil {
		s.onSend()
	}
	return s.err
}

func (s *recordingSender) sentFrames() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	frames := make([][]byte, len(s.frames))
	for i, frame := range s.frames {
		frames[i] = append([]byte(nil), frame...)
	}
	return frames
}

// recordingSendCloser adds close counting to recordingSender.
type recordingSendCloser struct {
	recordingSender
	closes int
}

func (s *recordingSendCloser) Close() error { s.closes++; return nil }

// newTestClient builds a client without opening a socket or receive loop.
func newTestClient() (*client, *recordingSendCloser) {
	sender := &recordingSendCloser{}
	c := &client{
		Options:    DefaultOptions(),
		SendCloser: sender,
		streams:    make(map[uint32]AwakeCloser),
		unaryID:    1,
		streamID:   2,
	}
	return c, sender
}

// mergedCallOptions exposes CallOption values as an inspectable header pointer.
func mergedCallOptions(opts ...CallOption) *api.CallOptions {
	merged := &api.CallOptions{}
	MergeCallOptions(merged, opts...)
	return merged
}

func clientStreamID(s *clientStream) uint32 {
	header := &api.CallOptions{}
	s.apply(header)
	return header.StreamID
}

// staticEncoding is a custom unpooled codec used by registry tests.
type staticEncoding struct {
	name string
	data []byte
}

func (c staticEncoding) Name() string                { return c.name }
func (c staticEncoding) Marshal(any) ([]byte, error) { return c.data, nil }
func (c staticEncoding) Unmarshal(data []byte, value any) error {
	*(value.(*[]byte)) = append([]byte(nil), data...)
	return nil
}
