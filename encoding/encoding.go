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

package encoding

import (
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/protobuf/proto"
)

// codec is the proto codec. It handles proto.Message only: protobuf in both
// directions, and Unimplemented for every other type. grpcx has one wire format,
// so a value that is not a proto.Message is refused instead of being encoded some
// other way — a transport that wants another format registers its own codec.
type stdCodec struct{}

// Name implements [encoding.Codec].
func (c stdCodec) Name() string {
	return Name
}

// Marshal implements [encoding.Codec].
func (c stdCodec) Marshal(v any) ([]byte, error) {
	if vv, ok := v.(proto.Message); ok {
		return proto.Marshal(vv)
	}
	return nil, status.Unimplemented.Err()
}

// Unmarshal implements [encoding.Codec].
func (c stdCodec) Unmarshal(p []byte, v any) error {
	if vv, ok := v.(proto.Message); ok {
		return proto.Unmarshal(p, vv)
	}
	return status.Unimplemented.Err()
}
