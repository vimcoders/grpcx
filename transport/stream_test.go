package transport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc/codes"
)

// newCall returns a unary call wired the way createUnary wires one, plus a
// counter the test can use to prove the deregistration happened exactly once.
// Cancel is a no-op so the counter only records what CloseSend deleted.
func newCall(ctx context.Context) (*unary, *int32) {
	var deregistered int32
	u := &unary{
		ctx:    ctx,
		id:     7,
		c:      make(chan *reply, 1),
		cancel: func() {},
		deleteStream: func(uint32) {
			deregistered++
		},
	}
	return u, &deregistered
}

// TestCallOptionsApplyOverridesNonZeroFields covers the merge shape: a non-zero
// field replaces what the destination carries, and a zero one leaves it alone.
func TestCallOptionsApplyOverridesNonZeroFields(t *testing.T) {
	dst := api.CallOptions{
		FullMethodName: "/api.EchoService/Echo",
		Timeout:        10,
		EncodingName:   "proto",
	}
	opt := CallOptions{
		FullMethodName: "/api.EchoService/Other",
		Timeout:        0,
		EncodingName:   "json",
	}

	opt.apply(&dst)

	if got := dst.FullMethodName; got != "/api.EchoService/Other" {
		t.Errorf("FullMethodName = %q, want the overriding method", got)
	}
	if got := dst.Timeout; got != 10 {
		t.Errorf("Timeout = %d, want the earlier value 10", got)
	}
	if got := dst.EncodingName; got != "json" {
		t.Errorf("EncodingName = %q, want json", got)
	}
}

// TestCallOptionsApplyAccumulatesMetadatas covers the exception to the override
// rule: metadata pairs are appended, so an option never drops what an earlier one
// added.
func TestCallOptionsApplyAccumulatesMetadatas(t *testing.T) {
	dst := api.CallOptions{Metadatas: []string{"a", "1"}}
	opt := CallOptions{Metadatas: []string{"b", "2"}}

	opt.apply(&dst)

	if got := dst.Metadatas; len(got) != 4 || got[0] != "a" || got[2] != "b" {
		t.Errorf("Metadatas = %v, want a 1 b 2", got)
	}
}

// TestCallOptionsApplyOnlyFillsAnEmptyStreamID covers the reversed stream rule: an
// option cannot move a frame off the stream the transport allocated for it, and it
// only supplies an id when the destination has none.
func TestCallOptionsApplyOnlyFillsAnEmptyStreamID(t *testing.T) {
	dst := api.CallOptions{StreamID: 5}
	opt := CallOptions{StreamID: 9}
	opt.apply(&dst)
	if got := dst.StreamID; got != 5 {
		t.Errorf("StreamID = %d, want the allocated 5", got)
	}

	dst = api.CallOptions{}
	opt.apply(&dst)
	if got := dst.StreamID; got != 9 {
		t.Errorf("StreamID = %d, want the option's 9", got)
	}
}

// TestMergeCallOptionsFollowsTheOrder covers the ordering: the list is applied
// left to right, so a later option overrides an earlier one field by field.
func TestMergeCallOptionsFollowsTheOrder(t *testing.T) {
	opt := api.CallOptions{}
	MergeCallOptions(&opt,
		&CallOptions{FullMethodName: "/first", Timeout: 1, Code: 1},
		&CallOptions{FullMethodName: "/second", Code: 0},
	)

	if got := opt.FullMethodName; got != "/second" {
		t.Errorf("FullMethodName = %q, want /second", got)
	}
	if got := opt.Timeout; got != 1 {
		t.Errorf("Timeout = %d, want the earlier 1", got)
	}
	if got := opt.Code; got != 1 {
		t.Errorf("Code = %d, want the earlier 1: the later option leaves a zero alone", got)
	}
}

// TestMergeCallOptionsSubstitutesNoDefault covers the promise the doc makes: an
// empty list leaves the destination untouched, so a caller can still tell that no
// timeout or encoding was named.
func TestMergeCallOptionsSubstitutesNoDefault(t *testing.T) {
	opt := api.CallOptions{}
	MergeCallOptions(&opt)

	if opt.Timeout != 0 || opt.EncodingName != "" || opt.FullMethodName != "" {
		t.Errorf("merged header names timeout=%d encoding=%q method=%q, want every field left at zero",
			opt.Timeout, opt.EncodingName, opt.FullMethodName)
	}
}

// TestWithCallOptionsCopiesEveryField covers the decoded-header wrapper: the
// handler side sees the call it was dispatched from, and the reply header
// repeats the subtype the peer named.
func TestWithCallOptionsCopiesEveryField(t *testing.T) {
	in := &api.CallOptions{
		Service:        "api.EchoService",
		FullMethodName: "/api.EchoService/Echo",
		Timeout:        5,
		Metadatas:      []string{"k", "v"},
		Code:           3,
		Desc:           "desc",
		StreamID:       11,
		EncodingName:   "json",
	}

	opt := WithCallOptions(in)
	out := api.CallOptions{}
	opt.apply(&out)
	if out.FullMethodName != in.FullMethodName || out.Service != in.Service ||
		out.Timeout != in.Timeout || out.Code != in.Code || out.Desc != in.Desc ||
		out.StreamID != in.StreamID || out.EncodingName != in.EncodingName {
		t.Errorf("copied header: method %q service %q timeout %d code %d desc %q stream %d subtype %q",
			out.FullMethodName, out.Service, out.Timeout, out.Code, out.Desc, out.StreamID, out.EncodingName)
	}
	if len(out.Metadatas) != 2 || out.Metadatas[0] != "k" {
		t.Errorf("Metadatas = %v, want k v", out.Metadatas)
	}
}

// TestCloseSendDeregistersOnce covers the half-close: the first call removes the
// call from the table, and a second one changes nothing — CloseSend stays
// repeatable while reporting success.
func TestCloseSendDeregistersOnce(t *testing.T) {
	u, deregistered := newCall(context.Background())

	if err := u.CloseSend(); err != nil {
		t.Fatalf("first CloseSend: %v", err)
	}
	if got := *deregistered; got != 1 {
		t.Errorf("closed the call %d times, want 1", got)
	}
	if err := u.CloseSend(); err != nil {
		t.Fatalf("second CloseSend: %v", err)
	}
	if got := *deregistered; got != 1 {
		t.Errorf("closed the call %d times after the second CloseSend, want 1", got)
	}
}

// TestCloseCancelsTheCallContext covers teardown: Close cancels, which is what
// wakes a recv parked on the context, and a repeated Close is harmless.
func TestCloseCancelsTheCallContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	u := &unary{ctx: ctx, cancel: cancel}

	if err := u.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("context error after Close = %v, want Canceled", err)
	}
	if err := u.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestHandleDeliversTheReply covers the handoff: the payload lands in the receive
// slot tagged with the call options, and the frame is not freed — the caller owns
// it from there.
func TestHandleDeliversTheReply(t *testing.T) {
	u, _ := newCall(context.Background())
	b := &countingBuffer{data: []byte("reply")}

	if err := u.Handle(context.Background(), b); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	r, err := u.recv()
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if got := string(r.ReadOnlyData()); got != "reply" {
		t.Errorf("reply = %q, want reply", got)
	}
	if b.freed != 0 {
		t.Errorf("Handle freed the payload %d times, want 0", b.freed)
	}
	r.Free()
	if b.freed != 1 {
		t.Errorf("the caller's Free reached the buffer %d times, want 1", b.freed)
	}
}

// TestHandleDropsAPayloadForAnEndedCall covers the guard: a reply that arrives
// after the call is gone goes back to the pool, because nobody would ever read it.
func TestHandleDropsAPayloadForAnEndedCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	u, _ := newCall(ctx)
	cancel()

	b := &countingBuffer{data: []byte("late")}
	if err := u.Handle(context.Background(), b); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if b.freed != 1 {
		t.Errorf("Handle freed the late payload %d times, want 1", b.freed)
	}
}

// TestHandleDropsAPayloadWhenTheSlotIsFull covers the second guard: one call
// parks one reply, so a second frame is dropped rather than waiting for a reader
// that will never come.
func TestHandleDropsAPayloadWhenTheSlotIsFull(t *testing.T) {
	u, _ := newCall(context.Background())
	parked := &countingBuffer{data: []byte("first")}
	occupied := &reply{Buffer: parked}
	u.c <- occupied

	b := &countingBuffer{data: []byte("second")}
	if err := u.Handle(context.Background(), b); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if b.freed != 1 {
		t.Errorf("Handle freed the extra payload %d times, want 1", b.freed)
	}
	if parked.freed != 0 {
		t.Errorf("Handle freed the parked reply %d times, want 0", parked.freed)
	}
}

// TestRecvReportsCanceled covers the context branch: a canceled call reports
// Canceled, which is what Close produces while it walks the table.
func TestRecvReportsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	u, _ := newCall(ctx)
	cancel()

	_, err := u.recv()
	if code := status.Code(err); code != codes.Canceled {
		t.Errorf("recv error code = %v, want Canceled", code)
	}
}

// TestRecvReportsUnavailableOnADeadline covers the other context branch: an
// expired deadline is reported as Unavailable, whichever deadline fired.
func TestRecvReportsUnavailableOnADeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	u, _ := newCall(ctx)

	<-ctx.Done()
	_, err := u.recv()
	if code := status.Code(err); code != codes.Unavailable {
		t.Errorf("recv error code = %v, want Unavailable", code)
	}
}

// TestRecvReturnsTheHandedReply covers the success branch: a frame already in the
// slot comes back as itself, not as a copy.
func TestRecvReturnsTheHandedReply(t *testing.T) {
	u, _ := newCall(context.Background())
	want := &reply{Buffer: &countingBuffer{data: []byte("reply")}}
	u.c <- want

	got, err := u.recv()
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if got != want {
		t.Errorf("recv = %p, want the parked reply %p", got, want)
	}
}
