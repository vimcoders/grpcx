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
	"errors"
	"sync"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

type clientStream struct {
	sender
	grpc.ClientStream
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

func (s *clientStream) Awake(ctx context.Context, recv Recver, opts ...CallOption) error {
	b, err := recv.Recv()
	if err != nil {
		return err
	}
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

func (s *clientStream) SendMsg(v any) error {
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	return s.send(v, s.opts...)
}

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
	for _, v := range reply.CallOptions {
		v.apply(&out)
	}
	if code := codes.Code(out.Code); code != codes.OK {
		return status.Error(code, out.Desc)
	}
	codec, err := s.GetCodec(encoding.Name)
	if err != nil {
		return err
	}
	return codec.Unmarshal(reply, v)
}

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
