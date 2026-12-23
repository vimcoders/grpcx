// Package metadata carries key/value pairs inside a call header.
//
// MD is an ordered []string with the key at even indexes and its value at the
// following odd index. Nothing is normalized: keys keep their case, duplicates
// are kept in input order, and Get returns the first exact key match. Keys
// reports each distinct key once, in first-appearance order.
//
// Pairs panics on an odd input count because that is programmer misuse;
// ParsePairs reports the same condition as an error and is what a caller
// handling untrusted input uses. The context helpers attach an MD to a context
// without copying it, and AppendToContext clones the parent slice before
// appending, so sibling contexts keep their own pairs.
package metadata
