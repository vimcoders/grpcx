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
	"google.golang.org/grpc/encoding"
	"google.golang.org/protobuf/proto"
)

// Name is the name of the codec.
const Name = "proto"

// Codec is an alias for encoding.Codec.
type Codec encoding.Codec

// codec is the proto codec. It handles proto.Message only: protobuf in both
// directions, and Unimplemented for every other type. grpcx has one wire format,
// so a value that is not a proto.Message is refused instead of being encoded some
// other way — a transport that wants another format registers its own codec.
type codec struct{}

// Name implements [encoding.Codec].
func (c *codec) Name() string {
	return Name
}

// Marshal implements [encoding.Codec].
func (c codec) Marshal(v any) ([]byte, error) {
	switch vv := v.(type) {
	case proto.Message:
		return proto.Marshal(vv)
	}
	return nil, status.Unimplemented.Err()
}

// Unmarshal implements [encoding.Codec].
func (c codec) Unmarshal(p []byte, v any) error {
	switch vv := v.(type) {
	case proto.Message:
		return proto.Unmarshal(p, vv)
	}
	return status.Unimplemented.Err()
}

var defaultCodec = &codec{}

// GetCodec returns the built-in codec. The subtype is ignored: grpcx has exactly
// one, so every name resolves to the same instance.
func GetCodec(contentSubtype string) encoding.Codec {
	return defaultCodec
}

// Marshal encodes msg through the built-in codec: protobuf for a proto.Message,
// Unimplemented for anything else. The transport does not route the call header
// through it — the header is marshalled by the client and server Codecs — so this
// stays the entry point for a caller that wants that encoding explicitly.
func Marshal(msg any) ([]byte, error) {
	codec := GetCodec(Name)
	return codec.Marshal(msg)
}

// Unmarshal decodes p into msg with the built-in codec. It is a standalone
// helper for callers that explicitly want protobuf decoding. Transport client
// headers instead use the registry codec passed to decodeCallOptions; server
// request headers always use transport's built-in defaultCodec.
func Unmarshal(p []byte, msg any) error {
	codec := GetCodec(Name)
	return codec.Unmarshal(p, msg)
}
