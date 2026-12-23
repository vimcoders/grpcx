// Package status re-exports the status and code helpers grpcx reports errors
// with.
//
// The predefined values mirror google.golang.org/grpc/codes one to one, so a
// caller reads a grpcx error the way it reads a gRPC one: Code returns the code,
// Convert returns the message, and Error builds one. An error that carries no
// status reads as codes.Unknown.
package status
