package grpcx

import (
	"context"

	"google.golang.org/grpc"
)

// UnaryClientInterceptor runs around a unary call. It receives the request and
// the reply by reference so it can mutate either, plus invoke, the connection
// the call is carried through, and returns the error the caller sees. The
// interceptor owns the decision of what to do with invoke: the default one
// hands the call straight to it.
type UnaryClientInterceptor func(ctx context.Context, method string, req any, reply any, invoke grpc.ClientConnInterface, opts ...grpc.CallOption) error
