package otel

import "github.com/vimcoders/grpcx/metadata"

// Metadatas is a TextMapCarrier with the same fields as grpcx.CallOptions.
// Set, Get and Keys operate on the Metadatas key/value slice, preserving
// insertion order and duplicate keys without normalizing key case.
type Metadatas struct {
	Metadatas metadata.MD
}

// Set appends one key/value pair without normalizing or replacing earlier keys.
func (x *Metadatas) Set(k, v string) {
	x.Metadatas = append(x.Metadatas, k, v)
}

// Get returns the value from the first case-sensitive key match. A missing key
// returns an empty string; when duplicate keys exist, the earliest value wins.
func (x *Metadatas) Get(k string) string {
	return x.Metadatas.Get(k)
}

// Keys returns every key in insertion order, including duplicates. The returned
// slice is independent of the carrier; an empty carrier returns nil.
func (x *Metadatas) Keys() []string {
	return x.Metadatas.Keys()
}
