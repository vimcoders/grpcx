// Package transport carries RPC calls over one length-prefixed frame stream per
// TCP connection.
//
// The client side (DialContext, ClientConnInterface) allocates a stream id per
// call, writes a header and payload frame pair, and dispatches replies from a
// receive loop. The server side (ServerOptions.Handle) reads one frame pair per
// call and dispatches on the service and method named in the header. Unary
// calls and client streams are implemented; server streams are refused with
// codes.Unimplemented.
//
// # Buffers
//
// Frame payloads come from a pool and carry one owner at a time: Free returns
// the storage and is called exactly once. RoundTrip hands the reply to its
// caller under that rule, and the server frees a request body after the handler
// returns. A zero-length frame arrives as an empty Buffer rather than nil, so
// every call has something to free.
//
// # Stream ids
//
// Unary calls take odd ids starting at 1 and client streams even ids starting
// at 2, while both kinds share one table and one maxStreams budget. Close
// cancels every live call and zeroes the budget, which later allocations read as
// codes.Unavailable.
//
// # Codecs
//
// Headers and bodies resolve through the process-wide registry in the encoding
// package, and an unknown or empty subtype falls back to the built-in protobuf
// codec.
package transport
