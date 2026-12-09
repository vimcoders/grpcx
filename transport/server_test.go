package transport

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// testEchoServer is a deterministic unary application service.
type testEchoServer struct {
	api.UnimplementedEchoServiceServer
}

func (s *testEchoServer) Echo(_ context.Context, request *api.EchoRequest) (*api.EchoResponse, error) {
	return &api.EchoResponse{Message: request.Message + "!"}, nil
}

func passThroughUnary(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	return handler(ctx, request)
}

// newTestInterceptor wires the default health service and EchoService to an
// in-memory sender without opening a network connection.
func newTestInterceptor(recorder *recordingSender) *interceptor {
	so := DefaultServerOptions()
	so.RegisterService(&api.EchoService_ServiceDesc, &testEchoServer{})
	return &interceptor{Options: so.Options, Sender: recorder, desc: so.desc, Codec: &defaultCodec{}}
}

// requestFrames builds one tracked header/body pair.
func requestFrames(t testing.TB, header *api.CallOptions, request proto.Message) (*sliceRecver, *testBuffer) {
	t.Helper()
	body := testMessageBuffer(t, request)
	return &sliceRecver{buffers: []Buffer{testMessageBuffer(t, header), body}}, body
}

// responseFrames decodes the latest response header and returns its raw body.
func responseFrames(t testing.TB, recorder *recordingSender) (*api.CallOptions, []byte) {
	t.Helper()
	frames := recorder.sentFrames()
	if len(frames) != 2 {
		t.Fatalf("response contains %d frames, want 2", len(frames))
	}
	header := &api.CallOptions{}
	if err := (&defaultCodec{}).Unmarshal(emptyBuffer(frames[0]), header); err != nil {
		t.Fatalf("decode response header: %v", err)
	}
	return header, frames[1]
}

func dispatchTestRequest(t testing.TB, i *interceptor, recv *sliceRecver) error {
	t.Helper()
	return i.interceptor(context.Background(), recv)
}

func TestServerInterceptorServesUnary(t *testing.T) {
	recorder := &recordingSender{}
	recv, body := requestFrames(t, &api.CallOptions{
		StreamID: 3, FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: encoding.Name,
	}, &api.EchoRequest{Message: "hello"})
	if err := dispatchTestRequest(t, newTestInterceptor(recorder), recv); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	header, data := responseFrames(t, recorder)
	response := &api.EchoResponse{}
	if err := (&defaultCodec{}).Unmarshal(emptyBuffer(data), response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if header.StreamID != 3 || codes.Code(header.Code) != codes.OK || response.Message != "hello!" || body.freed != 1 {
		t.Errorf("header/response/frees = %+v/%q/%d", header, response.Message, body.freed)
	}
}

func TestServerInterceptorServesBuiltInHealth(t *testing.T) {
	recorder := &recordingSender{}
	recv, body := requestFrames(t, &api.CallOptions{
		StreamID: 4, FullMethodName: api.HealthService_Ping_FullMethodName, EncodingName: encoding.Name,
	}, &api.PingRequest{})
	if err := dispatchTestRequest(t, newTestInterceptor(recorder), recv); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	header, data := responseFrames(t, recorder)
	if err := (&defaultCodec{}).Unmarshal(emptyBuffer(data), &api.PingResponse{}); err != nil {
		t.Fatalf("decode health response: %v", err)
	}
	if codes.Code(header.Code) != codes.OK || body.freed != 1 {
		t.Errorf("health header/frees = %+v/%d", header, body.freed)
	}
}

func TestServerInterceptorRoutesMultipleServices(t *testing.T) {
	recorder := &recordingSender{}
	so := DefaultServerOptions()
	so.RegisterService(&api.EchoService_ServiceDesc, &testEchoServer{})
	so.RegisterService(&grpc.ServiceDesc{
		ServiceName: "api.OtherService",
		Methods: []grpc.MethodDesc{{
			MethodName: "Echo",
			Handler: func(_ any, _ context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
				request := &api.EchoRequest{}
				if err := dec(request); err != nil {
					return nil, err
				}
				return &api.EchoResponse{Message: "other:" + request.Message}, nil
			},
		}},
	}, nil)
	i := &interceptor{Options: so.Options, Sender: recorder, desc: so.desc, Codec: &defaultCodec{}}
	recv, _ := requestFrames(t, &api.CallOptions{
		StreamID: 8, FullMethodName: "/api.OtherService/Echo", EncodingName: encoding.Name,
	}, &api.EchoRequest{Message: "route"})
	if err := dispatchTestRequest(t, i, recv); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	_, data := responseFrames(t, recorder)
	response := &api.EchoResponse{}
	if err := (&defaultCodec{}).Unmarshal(emptyBuffer(data), response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Message != "other:route" {
		t.Errorf("response = %q, want other:route", response.Message)
	}
}

func TestServerInterceptorReturnsUnimplemented(t *testing.T) {
	for _, method := range []string{"/api.EchoService/Missing", "/api.MissingService/Echo", "Echo"} {
		t.Run(method, func(t *testing.T) {
			recorder := &recordingSender{}
			recv, body := requestFrames(t, &api.CallOptions{
				StreamID: 5, FullMethodName: method, EncodingName: encoding.Name,
			}, &api.EchoRequest{})
			if err := dispatchTestRequest(t, newTestInterceptor(recorder), recv); err != nil {
				t.Fatalf("interceptor: %v", err)
			}
			header, _ := responseFrames(t, recorder)
			if codes.Code(header.Code) != codes.Unimplemented || header.Desc != method || body.freed != 1 {
				t.Errorf("header/frees = %+v/%d", header, body.freed)
			}
		})
	}
}

// TestServerInterceptorFreesBothFramesForMalformedHeader verifies the new read
// boundary: both frames are acquired before header decoding and always released.
func TestServerInterceptorFreesBothFramesForMalformedHeader(t *testing.T) {
	recorder := &recordingSender{}
	header := &testBuffer{data: []byte{0xff}}
	body := &testBuffer{data: []byte("body")}
	recv := &sliceRecver{buffers: []Buffer{header, body}}
	err := dispatchTestRequest(t, newTestInterceptor(recorder), recv)
	if err == nil || recv.calls != 2 || header.freed != 1 || body.freed != 1 || len(recorder.sentFrames()) != 0 {
		t.Errorf("error/calls/frees/frames = %v/%d/%d/%d/%d", err, recv.calls, header.freed, body.freed, len(recorder.sentFrames()))
	}
}

// TestServerInterceptorFreesHeaderWhenBodyReadFails verifies ownership of the
// header even when no complete request pair can be dispatched.
func TestServerInterceptorFreesHeaderWhenBodyReadFails(t *testing.T) {
	recorder := &recordingSender{}
	header := testMessageBuffer(t, &api.CallOptions{})
	recv := &sliceRecver{buffers: []Buffer{header}, err: io.ErrUnexpectedEOF}
	err := dispatchTestRequest(t, newTestInterceptor(recorder), recv)
	if !errors.Is(err, io.ErrUnexpectedEOF) || recv.calls != 2 || header.freed != 1 || len(recorder.sentFrames()) != 0 {
		t.Errorf("error/calls/header frees/frames = %v/%d/%d/%d", err, recv.calls, header.freed, len(recorder.sentFrames()))
	}
}

func TestServerInterceptorUnknownCodecStopsBeforeResponse(t *testing.T) {
	recorder := &recordingSender{}
	recv, body := requestFrames(t, &api.CallOptions{
		StreamID: 6, FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: "missing",
	}, &api.EchoRequest{})
	err := dispatchTestRequest(t, newTestInterceptor(recorder), recv)
	if status.Code(err) != codes.Unimplemented || len(recorder.sentFrames()) != 0 || body.freed != 1 {
		t.Errorf("error/frames/frees = %v/%d/%d", err, len(recorder.sentFrames()), body.freed)
	}
}

func TestDescHandleMapsHandlerError(t *testing.T) {
	d := desc{
		Options: DefaultOptions(),
		methods: []grpc.MethodDesc{{
			MethodName: "Echo",
			Handler: func(any, context.Context, func(any) error, grpc.UnaryServerInterceptor) (any, error) {
				return nil, status.Error(codes.ResourceExhausted, "busy")
			},
		}},
		unaryInt: passThroughUnary,
	}
	payload := testMessageBuffer(t, &api.EchoRequest{})
	value, info, err := d.Handle(context.Background(), payload, &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: encoding.Name,
	})
	if err != nil {
		t.Fatalf("unary: %v", err)
	}
	if _, ok := value.(*api.Empty); !ok || codes.Code(mergedCallOptions(info).Code) != codes.ResourceExhausted || payload.freed != 1 {
		t.Errorf("reply/header/frees = %T/%+v/%d", value, mergedCallOptions(info), payload.freed)
	}
}

func TestDescHandleValidatesMetadata(t *testing.T) {
	d := desc{Options: DefaultOptions(), unaryInt: passThroughUnary}
	payload := testMessageBuffer(t, &api.EchoRequest{})
	value, info, err := d.Handle(context.Background(), payload, &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: encoding.Name, Metadatas: []string{"odd"},
	})
	if err != nil {
		t.Fatalf("unary: %v", err)
	}
	header := mergedCallOptions(info)
	if _, ok := value.(*api.Empty); !ok || codes.Code(header.Code) != codes.InvalidArgument || payload.freed != 1 {
		t.Errorf("reply/header/frees = %T/%+v/%d", value, header, payload.freed)
	}
}

func TestDescHandlePassesMetadataToHandler(t *testing.T) {
	d := desc{
		Options: DefaultOptions(),
		methods: []grpc.MethodDesc{{
			MethodName: "Echo",
			Handler: func(_ any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
				if err := dec(&api.EchoRequest{}); err != nil {
					return nil, err
				}
				pairs, ok := metadata.GetMetadata(ctx)
				if !ok || pairs["request-key"] != "request-value" {
					return nil, errors.New("request metadata missing")
				}
				return &api.EchoResponse{Message: "metadata"}, nil
			},
		}},
		unaryInt: passThroughUnary,
	}
	payload := testMessageBuffer(t, &api.EchoRequest{})
	value, info, err := d.Handle(context.Background(), payload, &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: encoding.Name,
		Metadatas: []string{"request-key", "request-value"},
	})
	if err != nil {
		t.Fatalf("unary: %v", err)
	}
	if value.(*api.EchoResponse).Message != "metadata" || codes.Code(mergedCallOptions(info).Code) != codes.OK {
		t.Errorf("reply/header = %v/%+v", value, mergedCallOptions(info))
	}
}

func TestDescHandleEnforcesHeaderDeadline(t *testing.T) {
	d := desc{
		Options: DefaultOptions(),
		methods: []grpc.MethodDesc{{
			MethodName: "Echo",
			Handler: func(_ any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
				if err := dec(&api.EchoRequest{}); err != nil {
					return nil, err
				}
				<-ctx.Done()
				return &api.EchoResponse{}, nil
			},
		}},
		unaryInt: passThroughUnary,
	}
	payload := testMessageBuffer(t, &api.EchoRequest{})
	start := time.Now()
	value, info, err := d.Handle(context.Background(), payload, &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: encoding.Name, Timeout: 1,
	})
	if err != nil {
		t.Fatalf("unary: %v", err)
	}
	if _, ok := value.(*api.Empty); !ok || codes.Code(mergedCallOptions(info).Code) != codes.DeadlineExceeded {
		t.Errorf("reply/header = %T/%+v", value, mergedCallOptions(info))
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("deadline took %v", elapsed)
	}
}

func TestDefaultServerOptionsOwnIndependentRegistries(t *testing.T) {
	first := DefaultServerOptions(WithServerCodec(staticEncoding{name: "custom", data: []byte("first")}))
	second := DefaultServerOptions()
	if _, err := first.GetCodec("custom"); err != nil {
		t.Fatalf("first server custom codec: %v", err)
	}
	if _, err := second.GetCodec("custom"); status.Code(err) != codes.Unimplemented {
		t.Errorf("second server custom codec error = %v", err)
	}
	if first.unaryInt == nil || first.streamInt == nil || len(first.desc) != 1 || first.desc[0].name != api.HealthService_ServiceDesc.ServiceName {
		t.Errorf("default options were not initialized: interceptors/services = %v/%v/%d", first.unaryInt != nil, first.streamInt != nil, len(first.desc))
	}
}
