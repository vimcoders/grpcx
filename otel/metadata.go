package otel

import (
	"github.com/vimcoders/grpcx/metadata"
	"go.opentelemetry.io/otel/propagation"
)

// Compile time check that metadatas implements propagation.TextMapCarrier.
var _ propagation.TextMapCarrier = &metadatas{}

// metadatas adapts grpcx metadata to a TextMapCarrier by embedding metadata.MD.
// Set appends pairs and Get and Keys come from metadata.MD, so injection order
// and duplicate keys survive while key case is never normalized. It stays
// unexported: carriers are only built inside this package, so callers use the
// interceptors and WithCallOptions instead of the adapter itself.
type metadatas struct {
	metadata.MD
}

// Set appends one key/value pair to the carrier. Earlier pairs are kept, so a
// repeated key is stored again rather than overwritten; Get reports the first
// value written for that key.
//
// The pair goes in through metadata.Pairs and metadata.Join, so the carrier
// always takes fresh storage: an MD slice shared with the caller is never
// written into, even when it still has spare capacity.
func (md *metadatas) Set(k, v string) {
	in := metadata.Pairs(k, v)
	md.MD = metadata.Join(md.MD, in)
}
