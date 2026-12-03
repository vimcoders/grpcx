package transport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
)

// applyTo folds info into a concrete header so a test can inspect the reply
// options the handler returned. The result is a pointer because api.CallOptions
// carries protobuf state that must not be copied.
func applyTo(t *testing.T, info CallOption) *api.CallOptions {
	t.Helper()
	var out api.CallOptions
	info.apply(&out)
	return &out
}

// unaryCall runs d.Handle with one request frame and returns the decoded reply
// and reply options.
func unaryCall(t *testing.T, d defaultUnaryHandler, opts *api.CallOptions, req *api.EchoRequest) (any, *api.CallOptions, error) {
	t.Helper()
	payload := &trackedBuffer{data: marshalProto(t, req)}
	reply, info, err := d.Handle(context.Background(), &sliceRecver{bufs: []Buffer{payload}}, opts)
	if !payload.freed {
		t.Error("the request payload was not freed")
	}
	if err != nil {
		return reply, nil, err
	}
	return reply, applyTo(t, info), nil
}

// TestUnaryHandlerReturnsTheReplyAndHeader covers the success path: the handler
// decodes the payload, its answer comes back, and the reply header names the
// request stream and subtype.
func TestUnaryHandlerReturnsTheReplyAndHeader(t *testing.T) {
	d := defaultUnaryHandler{
		Options: withBuiltinCodec(),
		imp:     &testEcho{},
		Handler: echoHandler(),
	}
	opts := &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		StreamID:       4,
		EncodingName:   encoding.Name,
		Metadatas:      []string{"tenant", "acme"},
	}
	reply, info, err := unaryCall(t, d, opts, &api.EchoRequest{Message: "hi"})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	resp, ok := reply.(*api.EchoResponse)
	if !ok {
		t.Fatalf("reply is %T, want *api.EchoResponse", reply)
	}
	if resp.Message != "hi!" {
		t.Errorf("reply = %q, want hi!", resp.Message)
	}
	if info.Code != uint32(codes.OK) || info.StreamID != 4 || info.EncodingName != encoding.Name {
		t.Errorf("reply header = %+v, want OK on stream 4 in proto", info)
	}
}

// TestUnaryHandlerPassesMetadataToTheHandler covers context metadata: the header
// pairs reach the handler through the call context, lowercased keys included.
func TestUnaryHandlerPassesMetadataToTheHandler(t *testing.T) {
	var sawTenant string
	var sawOK bool
	d := defaultUnaryHandler{
		Options: withBuiltinCodec(),
		imp: &testEcho{echo: func(ctx context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
			sawTenant, sawOK = metadata.GetMetadataValue(ctx, "Tenant")
			return &api.EchoResponse{Message: req.Message}, nil
		}},
		Handler: echoHandler(),
	}
	opts := &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		StreamID:       4,
		EncodingName:   encoding.Name,
		Metadatas:      []string{"tenant", "acme"},
	}
	if _, _, err := unaryCall(t, d, opts, &api.EchoRequest{Message: "x"}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if !sawOK || sawTenant != "acme" {
		t.Errorf("handler saw (%q, %v), want acme", sawTenant, sawOK)
	}
}

// TestUnaryHandlerRejectsMalformedMetadata covers an odd pair count: it becomes
// an InvalidArgument reply, not a Go error.
func TestUnaryHandlerRejectsMalformedMetadata(t *testing.T) {
	d := defaultUnaryHandler{Options: withBuiltinCodec(), imp: &testEcho{}, Handler: echoHandler()}
	opts := &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		StreamID:       4,
		EncodingName:   encoding.Name,
		Metadatas:      []string{"lonely-key"},
	}
	reply, info, err := unaryCall(t, d, opts, &api.EchoRequest{Message: "x"})
	if err != nil {
		t.Fatalf("Handle returned a Go error: %v", err)
	}
	if _, ok := reply.(*api.Empty); !ok {
		t.Errorf("reply is %T, want *api.Empty", reply)
	}
	if info.Code != uint32(codes.InvalidArgument) || info.Desc == "" {
		t.Errorf("reply header = %+v, want InvalidArgument with a description", info)
	}
}

// TestUnaryHandlerRejectsAnUnknownSubtype covers a body codec the registry does
// not hold: InvalidArgument in the reply header, connection still usable.
func TestUnaryHandlerRejectsAnUnknownSubtype(t *testing.T) {
	d := defaultUnaryHandler{Options: withBuiltinCodec(), imp: &testEcho{}, Handler: echoHandler()}
	opts := &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		StreamID:       4,
		EncodingName:   "json",
	}
	reply, info, err := unaryCall(t, d, opts, &api.EchoRequest{Message: "x"})
	if err != nil {
		t.Fatalf("Handle returned a Go error: %v", err)
	}
	if _, ok := reply.(*api.Empty); !ok {
		t.Errorf("reply is %T, want *api.Empty", reply)
	}
	if info.Code != uint32(codes.InvalidArgument) {
		t.Errorf("code = %v, want InvalidArgument", codes.Code(info.Code))
	}
}

// TestUnaryHandlerTurnsAHandlerErrorIntoAStatus covers the service failure: the
// error's code and message travel in the reply header with an Empty body.
func TestUnaryHandlerTurnsAHandlerErrorIntoAStatus(t *testing.T) {
	d := defaultUnaryHandler{
		Options: withBuiltinCodec(),
		imp: &testEcho{echo: func(context.Context, *api.EchoRequest) (*api.EchoResponse, error) {
			return nil, status.Error(codes.NotFound, "no such row")
		}},
		Handler: echoHandler(),
	}
	opts := &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		StreamID:       4,
		EncodingName:   encoding.Name,
	}
	reply, info, err := unaryCall(t, d, opts, &api.EchoRequest{Message: "x"})
	if err != nil {
		t.Fatalf("Handle returned a Go error: %v", err)
	}
	if _, ok := reply.(*api.Empty); !ok {
		t.Errorf("reply is %T, want *api.Empty", reply)
	}
	if info.Code != uint32(codes.NotFound) || info.Desc != "no such row" {
		t.Errorf("reply header = (%v, %q), want NotFound/no such row", codes.Code(info.Code), info.Desc)
	}
}

// TestUnaryHandlerReportsAnExpiredDeadline covers a handler that overruns its
// context: the answer is replaced by DeadlineExceeded.
func TestUnaryHandlerReportsAnExpiredDeadline(t *testing.T) {
	d := defaultUnaryHandler{
		Options: withBuiltinCodec(),
		imp: &testEcho{echo: func(context.Context, *api.EchoRequest) (*api.EchoResponse, error) {
			time.Sleep(10 * time.Millisecond)
			return &api.EchoResponse{Message: "late"}, nil
		}},
		Handler: echoHandler(),
	}
	opts := &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName,
		StreamID:       4,
		EncodingName:   encoding.Name,
		Timeout:        1,
	}
	reply, info, err := unaryCall(t, d, opts, &api.EchoRequest{Message: "x"})
	if err != nil {
		t.Fatalf("Handle returned a Go error: %v", err)
	}
	if _, ok := reply.(*api.Empty); !ok {
		t.Errorf("reply is %T, want *api.Empty", reply)
	}
	if info.Code != uint32(codes.DeadlineExceeded) {
		t.Errorf("code = %v, want DeadlineExceeded", codes.Code(info.Code))
	}
}

// TestUnaryHandlerClampsTheDeadline covers the timeout precedence and ceiling:
// the header, WithServerTimeout and defaultTimeout are folded together and never
// exceed defaultTimeout.
func TestUnaryHandlerClampsTheDeadline(t *testing.T) {
	tests := []struct {
		name    string
		header  int64
		server  time.Duration
		ceiling time.Duration
	}{
		{name: "header wins", header: 5, server: 0, ceiling: 5 * time.Millisecond},
		{name: "server fallback", header: 0, server: 30 * time.Millisecond, ceiling: 30 * time.Millisecond},
		{name: "server cap", header: 0, server: 5 * time.Second, ceiling: defaultTimeout},
		{name: "header cap", header: 5000, server: 0, ceiling: defaultTimeout},
		{name: "header beats server", header: 5000, server: 40 * time.Millisecond, ceiling: defaultTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var remaining time.Duration
			var hadDeadline bool
			d := defaultUnaryHandler{
				Options: withBuiltinCodec(WithTimeout(tt.server)),
				imp: &testEcho{echo: func(ctx context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
					deadline, ok := ctx.Deadline()
					hadDeadline = ok
					remaining = time.Until(deadline)
					return &api.EchoResponse{Message: req.Message}, nil
				}},
				Handler: echoHandler(),
			}
			opts := &api.CallOptions{
				FullMethodName: api.EchoService_Echo_FullMethodName,
				StreamID:       4,
				EncodingName:   encoding.Name,
				Timeout:        tt.header,
			}
			if _, _, err := unaryCall(t, d, opts, &api.EchoRequest{Message: "x"}); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if !hadDeadline {
				t.Fatal("the handler ran without a deadline")
			}
			if remaining <= 0 || remaining > tt.ceiling {
				t.Errorf("remaining = %s, want (0, %s]", remaining, tt.ceiling)
			}
		})
	}
}

// TestUnaryHandlerReturnsAPayloadReadFailure covers the one error that is not
// turned into a reply: a broken request frame goes back to the dispatcher.
func TestUnaryHandlerReturnsAPayloadReadFailure(t *testing.T) {
	boom := errors.New("frame lost")
	d := defaultUnaryHandler{Options: withBuiltinCodec(), imp: &testEcho{}, Handler: echoHandler()}
	reply, info, err := d.Handle(context.Background(), &sliceRecver{err: boom}, &api.CallOptions{})
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
	if reply != nil || info != nil {
		t.Error("a read failure still produced a reply")
	}
}

// TestEmptyHandlerReportsUnimplemented covers the fallback: it consumes the
// payload and answers Unimplemented with the requested method in Desc.
func TestEmptyHandlerReportsUnimplemented(t *testing.T) {
	payload := &trackedBuffer{data: []byte("unused")}
	d := defaultEmptyHandler{}
	reply, info, err := d.Handle(context.Background(), &sliceRecver{bufs: []Buffer{payload}}, &api.CallOptions{
		FullMethodName: "/unknown.Service/Call",
		StreamID:       8,
		EncodingName:   encoding.Name,
	})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if !payload.freed {
		t.Error("the payload was not freed")
	}
	if _, ok := reply.(*api.Empty); !ok {
		t.Errorf("reply is %T, want *api.Empty", reply)
	}
	out := applyTo(t, info)
	if out.Code != uint32(codes.Unimplemented) || out.StreamID != 8 || out.Desc != "/unknown.Service/Call" {
		t.Errorf("reply header = %+v, want Unimplemented on stream 8", out)
	}
}

// TestEmptyHandlerReturnsAPayloadReadFailure covers a broken frame on the
// fallback path.
func TestEmptyHandlerReturnsAPayloadReadFailure(t *testing.T) {
	boom := errors.New("frame lost")
	d := defaultEmptyHandler{}
	if _, _, err := d.Handle(context.Background(), &sliceRecver{err: boom}, &api.CallOptions{}); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}
