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
	"context"
	"sync"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"google.golang.org/grpc"
)

type clientStream struct {
	grpc.ClientStream
	Options
	Sender
	ctx          context.Context
	id           uint32
	c            chan *reply
	cancel       context.CancelFunc
	deleteStream func(id uint32)
	opts         []CallOption
	sync.Once
}

func (s *clientStream) CloseSend() error {
	// CloseSend always reports success, so the close error is only cleanup.
	defer func() { _ = s.Close() }()
	s.Once.Do(func() {
		if s.deleteStream != nil {
			s.deleteStream(s.id)
		}
	})
	return nil
}

func (s *clientStream) Awake(ctx context.Context, b Buffer, opts ...CallOption) error {
	if s.ctx.Err() != nil {
		b.Free()
		return s.Close()
	}
	reply := &reply{CallOptions: opts, Buffer: b}
	select {
	case s.c <- reply:
		return nil
	default:
		b.Free()
		return s.Close()
	}
}

func (s *clientStream) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	return nil
}

func (s *clientStream) recv() (Buffer, error) {
	select {
	case r := <-s.c:
		return r.Buffer, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *clientStream) SendMsg(v any) error {
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	opt := api.CallOptions{StreamID: s.id}
	for _, o := range s.opts {
		o.apply(&opt)
	}
	send := sender{Options: s.Options, Sender: s.Sender}
	return send.send(v, WithCallOptions(&opt))
}

func (s *clientStream) RecvMsg(v any) error {
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	b, err := s.recv()
	if err != nil {
		return err
	}
	defer b.Free()
	codec, err := s.GetCodec(encoding.Name)
	if err != nil {
		return err
	}
	return codec.Unmarshal(b, v)
}

func (s *clientStream) Context() context.Context {
	return s.ctx
}

type defaultStreamHandler struct {
}

func (d defaultStreamHandler) Handle(ctx context.Context, recv Recver, opts *api.CallOptions) error {
	b, err := recv.Recv()
	if err != nil {
		return err
	}
	defer b.Free()
	return nil
}
