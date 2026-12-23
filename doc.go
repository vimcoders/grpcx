// Package grpcx is an RPC implementation that keeps gRPC's programming model
// and replaces HTTP/2 with a length-prefixed frame stream.
//
// A call travels as two frames on one TCP connection: a protobuf
// api.CallOptions header carrying the method, stream id, timeout, metadata and
// body subtype, then the payload. The framing and stream table follow
// containerd's ttrpc transport.
//
// # Compatibility
//
// Dial returns a ClientConnInterface, which embeds grpc.ClientConnInterface, so
// generated stubs and unary interceptors work unchanged. NewServer takes the
// *grpc.ServiceDesc values protoc already produced, so no code is regenerated.
// The wire format is grpcx's own: a grpcx peer cannot talk to a standard gRPC
// server.
//
// Unary calls and client streams are implemented. Server streams are not, and
// the transport answers them with codes.Unimplemented.
//
// # Packages
//
// The layers stay apart: transport owns the frame channel and the stream table,
// balancer picks a connection, resolver turns an endpoint into addresses,
// encoding holds the process-wide codec registry, metadata carries key/value
// pairs inside the call header, status mirrors grpc/codes, mem pools frame
// payloads, proxy routes calls by service and method, and otel bridges metadata
// to OpenTelemetry propagation.
package grpcx
