package otel

import (
	"github.com/vimcoders/grpcx/metadata"
	"go.opentelemetry.io/otel/propagation"
)

// Compile time check that MapCarrier implements the TextMapCarrier.
var _ propagation.TextMapCarrier = &Metadatas{}

// Metadatas is a TextMapCarrier with the same fields as grpcx.CallOptions.
// Set, Get and Keys operate on the Metadatas key/value slice, preserving
// insertion order and duplicate keys without normalizing key case.
type Metadatas struct {
	metadata.MD
}

// Set appends one key/value pair without normalizing or replacing earlier keys.
func (x *Metadatas) Set(k, v string) {
	x.MD = append(x.MD, k, v)
}
