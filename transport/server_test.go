package transport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/mem"
	"github.com/vimcoders/grpcx/metadata"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

type testEchoServer struct {
	api.UnimplementedEchoServiceServer
}

func (s *testEchoServer) Echo(_ context.Context, request *api.EchoRequest) (*api.EchoResponse, error) {
	return &api.EchoResponse{Message: request.Message + "!"}, nil
}

func passThroughUnary(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	return handler(ctx, request)
}

func newTestInterceptor(recorder *recordingSender) *interceptor {
	so := DefaultServerOptions()
	so.RegisterService(&api.EchoService_ServiceDesc, &testEchoServer{})
	return &interceptor{
		Options: so.Options, Sender: recorder, desc: so.desc,
		CodecV2: encoding.GetCodec(encoding.Name),
	}
}

func requestFrames(t testing.TB, header *api.CallOptions, request proto.Message) (*sliceRecver, *testBuffer) {
	t.Helper()
	body := testMessageBuffer(t, request)
	return &sliceRecver{buffers: []mem.Buffer{testMessageBuffer(t, header), body}}, body
}

func responseFrames(t testing.TB, recorder *recordingSender) (*api.CallOptions, []byte) {
	t.Helper()
	frames := recorder.sentFrames()
	if len(frames) != 2 {
		t.Fatalf("response contains %d frames, want 2", len(frames))
	}
	header := decodeCallOptions(t, frames[0])
	return header, frames[1]
}

func dispatchTestRequest(t testing.TB, i *interceptor, recv *sliceRecver) error {
	t.Helper()
	return i.interceptor(context.Background(), recv)
}

func TestDefaultServerOptionsRegistersNoServices(t *testing.T) {
	so := DefaultServerOptions()
	if len(so.desc) != 0 {
		t.Errorf("default services = %d, want 0", len(so.desc))
	}
	if so.unaryInt == nil || so.streamInt == nil {
		t.Error("default interceptors are nil")
	}
	if so.Options.Timeout() != defaultTimeout {
		t.Errorf("Timeout = %v, want %v", so.Options.Timeout(), defaultTimeout)
	}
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
	if err := encoding.GetCodec(encoding.Name).Unmarshal(newTestBuffer(data), response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if header.StreamID != 3 || codes.Code(header.Code) != codes.OK || response.Message != "hello!" || body.freed.Load() != 1 {
		t.Errorf("header/response/frees = %+v/%q/%d", header, response.Message, body.freed.Load())
	}
}

func TestServerHealthIsUnimplementedUnlessRegistered(t *testing.T) {
	recorder := &recordingSender{}
	recv, body := requestFrames(t, &api.CallOptions{
		StreamID: 4, FullMethodName: api.HealthService_Ping_FullMethodName, EncodingName: encoding.Name,
	}, &api.PingRequest{})
	if err := dispatchTestRequest(t, newTestInterceptor(recorder), recv); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	header, _ := responseFrames(t, recorder)
	if codes.Code(header.Code) != codes.Unimplemented || body.freed.Load() != 1 {
		t.Errorf("health header/frees = %+v/%d", header, body.freed.Load())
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
	i := &interceptor{Options: so.Options, Sender: recorder, desc: so.desc, CodecV2: encoding.GetCodec(encoding.Name)}
	recv, _ := requestFrames(t, &api.CallOptions{
		StreamID: 8, FullMethodName: "/api.OtherService/Echo", EncodingName: encoding.Name,
	}, &api.EchoRequest{Message: "route"})
	if err := dispatchTestRequest(t, i, recv); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	_, data := responseFrames(t, recorder)
	response := &api.EchoResponse{}
	if err := encoding.GetCodec(encoding.Name).Unmarshal(newTestBuffer(data), response); err != nil {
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
			if codes.Code(header.Code) != codes.Unimplemented || header.Desc != method || body.freed.Load() != 1 {
				t.Errorf("header/frees = %+v/%d", header, body.freed.Load())
			}
		})
	}
}

func TestServerInterceptorConsumesBodyBeforeHeaderDecode(t *testing.T) {
	recorder := &recordingSender{}
	header := newTestBuffer([]byte{0xff})
	body := newTestBuffer([]byte("already received"))
	recv := &sliceRecver{buffers: []mem.Buffer{header, body}}
	err := dispatchTestRequest(t, newTestInterceptor(recorder), recv)
	if err == nil || recv.calls != 2 || header.freed.Load() != 1 || body.freed.Load() != 1 || len(recorder.sentCalls()) != 0 {
		t.Errorf("error/calls/frees/calls = %v/%d/%d/%d/%d", err, recv.calls, header.freed.Load(), body.freed.Load(), len(recorder.sentCalls()))
	}
}

func TestServerUnknownSubtypeUsesProtobufFallback(t *testing.T) {
	recorder := &recordingSender{}
	recv, body := requestFrames(t, &api.CallOptions{
		StreamID: 6, FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: "missing",
	}, &api.EchoRequest{Message: "fallback"})
	if err := dispatchTestRequest(t, newTestInterceptor(recorder), recv); err != nil {
		t.Fatalf("interceptor with unknown subtype: %v", err)
	}
	header, data := responseFrames(t, recorder)
	if codes.Code(header.Code) != codes.OK || header.EncodingName != "missing" || body.freed.Load() != 1 {
		t.Errorf("header/frees = %+v/%d", header, body.freed.Load())
	}
	var response api.EchoResponse
	if err := encoding.GetCodec("missing").Unmarshal(newTestBuffer(data), &response); err != nil {
		t.Fatalf("decode fallback response: %v", err)
	}
	if response.Message != "fallback!" {
		t.Errorf("Message = %q, want fallback!", response.Message)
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
		t.Fatalf("Handle: %v", err)
	}
	if _, ok := value.(*api.Empty); !ok || codes.Code(mergedCallOptions(info).Code) != codes.ResourceExhausted {
		t.Errorf("reply/header = %T/%+v", value, mergedCallOptions(info))
	}
	if payload.freed.Load() != 0 {
		t.Error("desc.Handle freed the borrowed request body")
	}
}

func TestDescHandleValidatesMetadata(t *testing.T) {
	d := desc{Options: DefaultOptions(), unaryInt: passThroughUnary}
	payload := testMessageBuffer(t, &api.EchoRequest{})
	value, info, err := d.Handle(context.Background(), payload, &api.CallOptions{
		FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: encoding.Name, Metadatas: []string{"odd"},
	})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	header := mergedCallOptions(info)
	if _, ok := value.(*api.Empty); !ok || codes.Code(header.Code) != codes.InvalidArgument {
		t.Errorf("reply/header = %T/%+v", value, header)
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
		t.Fatalf("Handle: %v", err)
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
		t.Fatalf("Handle: %v", err)
	}
	if _, ok := value.(*api.Empty); !ok || codes.Code(mergedCallOptions(info).Code) != codes.DeadlineExceeded {
		t.Errorf("reply/header = %T/%+v", value, mergedCallOptions(info))
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("deadline took %v", elapsed)
	}
}

func TestServerInterceptorPropagatesSenderFailure(t *testing.T) {
	boom := errors.New("write")
	recorder := &recordingSender{err: boom}
	recv, _ := requestFrames(t, &api.CallOptions{
		StreamID: 3, FullMethodName: api.EchoService_Echo_FullMethodName, EncodingName: encoding.Name,
	}, &api.EchoRequest{})
	if err := dispatchTestRequest(t, newTestInterceptor(recorder), recv); !errors.Is(err, boom) {
		t.Errorf("interceptor error = %v, want write failure", err)
	}
}
