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

package transport

import (
	"cmp"
	"context"
	"errors"
	"sync"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc/codes"
	imetadata "google.golang.org/grpc/metadata"
)

// clientStream is the client-side state of a non-server-streaming RPC. Sender
// carries the connection, and its embedded Options the codec registry, both
// copied from client. CallOption retains the method plus the allocated stream id
// and subtype, and imetadatas holds the last reply's metadata for Trailer.
//
// Context, SendMsg, RecvMsg, CloseSend, Header and Trailer are implemented
// directly. Header reports the request metadata the stream carries; Trailer
// reports the last reply's metadata. Neither waits on the peer.
type clientStream struct {
	Sender
	Options
	sync.Once
	CallOption
	imetadatas   []string
	c            chan *reply
	deleteStream func(id uint32)
	ctx          context.Context
	cancel       context.CancelFunc
}

// Header returns the request metadata as gRPC metadata pairs. grpcx carries no
// separate response header, so this is the call metadata encoded in the stream's
// CallOption, not anything the peer sent back.
func (s *clientStream) Header() (imetadata.MD, error) {
	in := api.CallOptions{}
	s.apply(&in)
	return imetadata.Pairs(in.Metadatas...), nil
}

// Trailer returns the metadata of the last reply RecvMsg decoded, as gRPC
// metadata pairs.
func (s *clientStream) Trailer() imetadata.MD {
	return imetadata.Pairs(s.imetadatas...)
}

// CloseSend removes the stream from the connection table once and then cancels
// the whole stream context. It sends no end-of-stream frame, so it does not
// implement gRPC's half-close semantics: a subsequent RecvMsg sees cancellation.
// The once protects deregistration, while cancellation remains idempotent.
func (s *clientStream) CloseSend() error {
	// CloseSend always reports success, so the close error is only cleanup.
	defer func() { _ = s.Close() }()
	s.Once.Do(func() {
		in := api.CallOptions{}
		s.apply(&in)
		if s.deleteStream != nil {
			s.deleteStream(in.StreamID)
		}
	})
	return nil
}

// Awake reads one response payload from recv and queues it with its decoded
// header options. A successful handoff transfers buffer ownership to RecvMsg.
// If the stream has ended, or its single receive slot is already occupied, Awake
// frees the new payload, cancels the stream and returns nil. ctx is accepted for
// dispatch symmetry; stream lifetime is controlled by s.ctx.
func (s *clientStream) Awake(ctx context.Context, recv Recver, opt CallOption) error {
	b, err := recv.Recv()
	if err != nil {
		return err
	}
	if s.ctx.Err() != nil {
		b.Free()
		return s.Close()
	}
	reply := &reply{CallOption: opt, Buffer: b}
	select {
	case s.c <- reply:
		return nil
	default:
		b.Free()
		return s.Close()
	}
}

// Close cancels the stream context. It is safe to repeat and does not close the
// receive channel; blocked recv calls wake through the context branch instead.
func (s *clientStream) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	return nil
}

// SendMsg encodes v through the embedded sender and writes one header/payload
// pair. The header was built by createStream with the allocated id and
// encoding.Name already set. Caller options may select another registered body
// subtype but cannot replace the id. An already-ended stream returns its context
// error without writing.
func (s *clientStream) SendMsg(v any) error {
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	sender := sender{Options: s.Options, Sender: s.Sender}
	return sender.send(v, s.CallOption)
}

// RecvMsg returns the stream context's error at once if the stream has already
// ended. Otherwise it waits for one response, applies the reply status, then
// decodes into v and frees the payload. A non-OK code becomes a status error with
// the peer's description. An OK payload is decoded through the codec named by the
// reply, or encoding.Name when that name is empty; a name this side does not
// register is Unimplemented. The reply metadata is kept for Trailer.
func (s *clientStream) RecvMsg(v any) error {
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	reply, err := s.recv()
	if err != nil {
		return err
	}
	defer reply.Free()
	var out api.CallOptions
	reply.apply(&out)
	s.imetadatas = out.Metadatas
	if code := codes.Code(out.Code); code != codes.OK {
		return status.Error(code, out.Desc)
	}
	codec, err := s.GetCodec(cmp.Or(out.EncodingName, encoding.Name))
	if err != nil {
		return err
	}
	return codec.Unmarshal(reply, v)
}

// recv waits for a queued response or stream termination. Cancellation maps to
// codes.Canceled and deadline expiry to codes.Unavailable. A closed receive
// channel also reports Canceled; normal Close cancels without closing it.
func (s *clientStream) recv() (*reply, error) {
	select {
	case <-s.ctx.Done():
		if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
			return nil, status.Unavailable.Err()
		}
		return nil, status.Canceled.Err()
	case response, ok := <-s.c:
		if !ok {
			return nil, status.Canceled.Err()
		}
		return response, nil
	}
}

// Context returns the stream-specific context derived by createUnary or
// createStream.
func (s *clientStream) Context() context.Context {
	return s.ctx
}

// type defaultStreamHandler struct {
// 	grpc.StreamHandler
// 	streamInt grpc.StreamServerInterceptor
// 	imp       any
// 	sender
// }

// func (d defaultStreamHandler) Handle(ctx context.Context, opts *api.CallOptions) (AwakeCloser, error) {
// 	s := serverStream{
// 		id:     opts.StreamID,
// 		c:      make(chan Buffer, 1),
// 		sender: d.sender,
// 	}
// 	go d.streamInt(d.imp, &s, &grpc.StreamServerInfo{}, d.StreamHandler)
// 	return &s, nil
// }

// type serverStream struct {
// 	grpc.ServerStream
// 	AwakeCloser
// 	id uint32
// 	c  chan Buffer
// 	sender
// }

// func (s *serverStream) Awake(ctx context.Context, recv Recver, opts ...CallOption) error {
// 	b, err := recv.Recv()
// 	if err != nil {
// 		return err
// 	}
// 	select {
// 	case s.c <- b:
// 		return nil
// 	default:
// 		b.Free()
// 	}
// 	return nil
// }

// func (s *serverStream) SendMsg(v any) error {
// 	return s.send(v, &CallOptions{StreamID: s.id})
// }

// func (s *serverStream) RecvMsg(v any) error {
// 	b := <-s.c
// 	defer b.Free()
// 	codec, err := s.GetCodec(encoding.Name)
// 	if err != nil {
// 		return err
// 	}
// 	return codec.Unmarshal(b, v)
// }
