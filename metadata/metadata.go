/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package metadata

import (
	"context"
	"fmt"
	"slices"
)

// MD is the metadata type: an ordered key/value pair slice carried in the
// request header, with the key at even indexes and its value at the following
// odd index. Duplicate keys are allowed, so lookup order matters: Get returns
// the first pair whose key matches exactly.
type MD []string

// ParsePairs returns an MD holding kv as given. It rejects an odd input count
// instead of panicking, so callers handling untrusted input can turn the error
// into a protocol response.
//
// No normalization is applied: keys keep their case, duplicate keys are all
// retained in input order, values are stored verbatim, and a key beginning with
// "grpc-" is stored like any other because the header is grpcx's own. The
// returned MD aliases kv rather than copying it, so the caller must not reuse
// kv afterwards.
func ParsePairs(kv ...string) (MD, error) {
	if len(kv)%2 == 1 {
		return nil, fmt.Errorf("metadata: odd number of key/value inputs: %d", len(kv))
	}
	return kv, nil
}

// Pairs returns an MD formed by the mapping of key, value ... It preserves the
// original local-call contract: an odd input count is programmer misuse and
// panics with ParsePairs's error. Use ParsePairs when the input is untrusted.
func Pairs(kv ...string) MD {
	md, err := ParsePairs(kv...)
	if err != nil {
		panic(err)
	}
	return md
}

// Get returns the value of the first pair whose key equals k exactly. The
// comparison is case-sensitive and does not normalize k, so a caller storing
// mixed-case keys must query them with the same spelling. A missing key returns
// an empty string, which is indistinguishable from a stored empty value. A
// trailing key without a value, possible only when MD is built directly rather
// than with ParsePairs, is also treated as a miss instead of panicking.
func (md MD) Get(k string) string {
	for i := 0; i+1 < len(md); i += 2 {
		if k == md[i] {
			return md[i+1]
		}
	}
	return ""
}

// Keys returns each distinct key once, in first-appearance order, so duplicates
// are collapsed rather than repeated. The returned slice is newly allocated and
// does not share storage with md.
func (md MD) Keys() []string {
	var out []string
	for i := 0; i < len(md); i += 2 {
		if ok := slices.Contains(out, md[i]); ok {
			continue
		}
		out = append(out, md[i])
	}
	return out
}

// Clone returns an independent copy of md with the same length and capacity.
// A nil receiver produces an empty, non-nil MD, so the result is always safe to
// append to. The strings themselves are immutable and need no deeper copy.
func (md MD) Clone() MD {
	clone := make(MD, len(md))
	copy(clone, md)
	return clone
}

type metadataKey struct{}

// GetMetadata retrieves the MD stored in ctx. The returned slice is not copied:
// it aliases the stored pairs, so appending within capacity or mutating an
// element is visible through every context carrying the same MD. A nil MD stored
// by WithMetadata is still reported present.
func GetMetadata(ctx context.Context) (MD, bool) {
	if md, ok := ctx.Value(metadataKey{}).(MD); ok {
		return md, true
	}
	return nil, false
}

// WithMetadata derives a context carrying md without copying it. A nil MD
// is still reported as present by GetMetadata.
func WithMetadata(ctx context.Context, md MD) context.Context {
	return context.WithValue(ctx, metadataKey{}, md)
}

// AppendToContext derives a context whose metadata is md followed by kv,
// preserving order and duplicates rather than replacing existing pairs. Keys are
// not normalized and values are kept verbatim; when a key now appears twice, Get
// still reports the earlier value.
//
// If ctx already carries metadata, AppendToContext copies that slice into a new
// one before appending, so the parent context and its siblings keep their
// original pairs. A present but nil MD is therefore treated as empty. Both
// branches validate kv through Pairs, so an odd input count panics with
// ParsePairs's error.
func AppendToContext(ctx context.Context, kv ...string) context.Context {
	md, ok := GetMetadata(ctx)
	if !ok {
		return WithMetadata(ctx, Pairs(kv...))
	}
	in := Join(md, Pairs(kv...))
	return WithMetadata(ctx, in)
}

// Join concatenates the pairs of every md in argument order into a new MD,
// keeping duplicates and never normalizing case. A repeated key therefore
// appears once per occurrence, in the order given, and Get still reports the
// first value.
//
// The result shares no storage with any argument, so appending to it or
// mutating an element leaves the inputs untouched. Join with no arguments
// returns an empty, non-nil MD.
func Join(mds ...MD) MD {
	out := MD{}
	for _, md := range mds {
		out = append(out, md...)
	}
	return out
}
