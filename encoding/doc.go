// Package encoding holds the codec registry every transport resolves through.
//
// The registry is process-wide and keyed by the lowercased codec name: a
// registration replaces any earlier entry under that key, including the built-in
// protobuf codec. Lookup falls back to that built-in codec for an unknown or
// empty name, so a caller always receives something to encode with.
//
// CodecV2 is the buffer-based contract the transports use. CodecV1 adapts gRPC's
// byte-slice codec, and its result never enters the frame pool. Registrations
// share no lock with lookups, so they have to finish before calls are in flight.
package encoding
