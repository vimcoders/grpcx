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
	"maps"
	"strings"
)

// MD is the metadata type: string keys mapped to string values, carried in the
// request header.
type MD map[string]string

// ParsePairs returns an MD formed by the mapping of key, value ... It rejects
// an odd input count instead of panicking, so callers handling untrusted input
// can turn the error into a protocol response.
//
// Keys are lowercased as they are stored; the value is kept verbatim. No
// character set is enforced here, and a key beginning with "grpc-" is stored like
// any other: the header is grpcx's own, so the gRPC reserved-prefix rule does not
// apply. A repeated key keeps the last value.
func ParsePairs(kv ...string) (MD, error) {
	if len(kv)%2 == 1 {
		return nil, fmt.Errorf("metadata: odd number of key/value inputs: %d", len(kv))
	}
	md := make(MD, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		md[strings.ToLower(kv[i])] = kv[i+1]
	}
	return md, nil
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

// Get returns the value stored for key. The lookup lowercases key first,
// matching how Pairs, AppendToContext and Set store keys. A missing key returns
// an empty string; use a direct map lookup when presence must be distinguished
// from an explicitly stored empty value.
func (m MD) Get(key string) string {
	key = strings.ToLower(key)
	if v, ok := m[key]; ok {
		return v
	}
	return ""
}

// Clone returns an independent, non-nil copy of m. A nil receiver produces an
// initialized empty map, so writing to the returned map is safe. The string keys
// and values themselves are immutable and need no deeper copy.
func (m MD) Clone() MD {
	clone := make(MD, len(m))
	maps.Copy(clone, m)
	return clone
}

type metadataKey struct{}

// GetMetadata retrieves the MD stored in ctx. The returned map is not copied:
// mutations are visible through every context that carries the same map.
func GetMetadata(ctx context.Context) (MD, bool) {
	metadata, ok := ctx.Value(metadataKey{}).(MD)
	return metadata, ok
}

// WithMetadata derives a context carrying md without copying the map. A nil MD
// is still reported as present by GetMetadata.
func WithMetadata(ctx context.Context, md MD) context.Context {
	return context.WithValue(ctx, metadataKey{}, md)
}

// AppendToContext derives a context with kv merged into its metadata. Keys are
// lowercased and a repeated key keeps the last value. An odd input count panics.
//
// If ctx already carries metadata, AppendToContext clones the map before writing
// kv, so the parent context and siblings remain unchanged. Because Clone always
// initializes its result, a present but nil MD is treated as empty. Without
// metadata, Pairs allocates the new map directly.
func AppendToContext(ctx context.Context, kv ...string) context.Context {
	if len(kv)%2 == 1 {
		panic(fmt.Sprintf("metadata: AppendToContext got an odd number of input pairs for metadata: %d", len(kv)))
	}
	md, ok := GetMetadata(ctx)
	if !ok {
		return WithMetadata(ctx, Pairs(kv...))
	}
	m := md.Clone()
	for i := 0; i+1 < len(kv); i += 2 {
		m[strings.ToLower(kv[i])] = kv[i+1]
	}
	return WithMetadata(ctx, m)
}

// Set stores value under the lowercased key, replacing any previous value. Like
// every assignment to a nil map, Set on a nil MD panics.
func (m MD) Set(k, v string) {
	m[strings.ToLower(k)] = v
}

// Keys returns the stored keys in unspecified map iteration order. The returned
// slice is independent of m.
func (m MD) Keys() []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
