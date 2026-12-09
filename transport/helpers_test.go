package transport

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/mem"
	"google.golang.org/protobuf/proto"
)

// testBuffer is an unpooled mem.Buffer that records ownership handoffs.
type testBuffer struct {
	data  []byte
	freed atomic.Int32
}

func newTestBuffer(data []byte) *testBuffer {
	return &testBuffer{data: append([]byte(nil), data...)}
}

func (b *testBuffer) Free()                { b.freed.Add(1) }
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
	buffers []mem.Buffer
	err     error
	calls   int
}

func (r *sliceRecver) Recv() (mem.Buffer, error) {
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

// recordingSender snapshots every header/payload write as independent bytes.
type recordingSender struct {
	mu     sync.Mutex
	calls  [][][]byte
	err    error
	onSend func([][]byte) error
}

func (s *recordingSender) Send(frames ...[]byte) error {
	copied := make([][]byte, len(frames))
	for i := range frames {
		copied[i] = append([]byte(nil), frames[i]...)
	}
	s.mu.Lock()
	s.calls = append(s.calls, copied)
	hook := s.onSend
	err := s.err
	s.mu.Unlock()
	if hook != nil {
		return hook(copied)
	}
	return err
}

func (s *recordingSender) sentCalls() [][][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := make([][][]byte, len(s.calls))
	for i := range s.calls {
		calls[i] = make([][]byte, len(s.calls[i]))
		for j := range s.calls[i] {
			calls[i][j] = append([]byte(nil), s.calls[i][j]...)
		}
	}
	return calls
}

func (s *recordingSender) sentFrames() [][]byte {
	calls := s.sentCalls()
	if len(calls) == 0 {
		return nil
	}
	return calls[len(calls)-1]
}

// recordingSendCloser adds close counting to recordingSender.
type recordingSendCloser struct {
	*recordingSender
	closes atomic.Int32
}

func newRecordingSendCloser() *recordingSendCloser {
	return &recordingSendCloser{recordingSender: &recordingSender{}}
}

func (s *recordingSendCloser) Close() error {
	s.closes.Add(1)
	return nil
}

// newTestClient builds a client without opening a socket or receive loop.
func newTestClient() (*client, *recordingSendCloser) {
	sender := newRecordingSendCloser()
	return &client{
		Options:    DefaultOptions(),
		SendCloser: sender,
		streams:    make(map[uint32]AwakeCloser),
		unaryID:    1,
		streamID:   2,
		CodecV2:    encoding.GetCodec(encoding.Name),
	}, sender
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

func decodeCallOptions(t testing.TB, wire []byte) *api.CallOptions {
	t.Helper()
	var out api.CallOptions
	if err := encoding.GetCodec(encoding.Name).Unmarshal(newTestBuffer(wire), &out); err != nil {
		t.Fatalf("decode CallOptions: %v", err)
	}
	return &out
}

// staticEncoding is a custom unpooled V1 codec used by registry tests.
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

func newTestClientStream(ctx context.Context) (*clientStream, *recordingSender, context.CancelFunc) {
	child, cancel := context.WithCancel(ctx)
	recorder := &recordingSender{}
	header := &api.CallOptions{
		StreamID:       2,
		FullMethodName: "/api.EchoService/Upload",
		EncodingName:   encoding.Name,
		Metadatas:      []string{"request-key", "request-value"},
	}
	return &clientStream{
		CallOption: WithCallOptions(header),
		Options:    DefaultOptions(),
		Sender:     recorder,
		ctx:        child,
		cancel:     cancel,
		c:          make(chan *reply, 1),
	}, recorder, cancel
}
