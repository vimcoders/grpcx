package otel

import (
	"github.com/vimcoders/grpcx/metadata"
	"go.opentelemetry.io/otel/propagation"
)

// Compile time check that MapCarrier implements the TextMapCarrier.
var _ propagation.TextMapCarrier = &Metadatas{}

// Metadatas adapts grpcx metadata to a TextMapCarrier by embedding metadata.MD.
// Set appends pairs and Get and Keys come from metadata.MD, so injection order
// and duplicate keys survive while key case is never normalized.
type Metadatas struct {
	metadata.MD
}

// Set appends one key/value pair to the carrier. Earlier pairs are kept, so a
// repeated key is stored again rather than overwritten; Get reports the first
// value written for that key.
func (x *Metadatas) Set(k, v string) {
	x.MD = append(x.MD, k, v)
}
