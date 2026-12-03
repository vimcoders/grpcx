package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"

	"github.com/vimcoders/grpcx"
	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/proxy"
	"github.com/vimcoders/grpcx/transport"
)

type defaultBuffer []byte

func (d defaultBuffer) ReadOnlyData() []byte {
	return d
}

func (d defaultBuffer) Free() {}

type channel struct {
	io.ReadCloser
	http.ResponseWriter
}

func (ch channel) Recv() (transport.Buffer, error) {
	defer ch.ReadCloser.Close()
	b, err := io.ReadAll(ch.ReadCloser)
	if err != nil {
		return nil, err
	}
	return defaultBuffer(b), nil
}

func (ch channel) Send(b ...[]byte) error {
	for _, v := range b {
		if _, err := ch.ResponseWriter.Write(v); err != nil {
			return err
		}
	}
	return nil
}

type Session struct {
	grpcx.ClientConnInterface
}

func (s *Session) interceptor(ctx context.Context, recv transport.Recver, send transport.Sender, opts ...grpcx.CallOption) error {
	b, err := recv.Recv()
	if err != nil {
		return err
	}
	defer b.Free()
	reply, err := s.RoundTrip(ctx, b.ReadOnlyData(), opts...)
	if err != nil {
		return err
	}
	defer reply.Free()
	return send.Send(b.ReadOnlyData())
}

// StdHandler implements api.EchoServiceServer by echoing the request message.
type StdHandler struct {
	api.UnimplementedEchoServiceServer
	grpcx.ClientConnInterface
}

// Echo returns the request message unchanged.
func (h *StdHandler) Echo(ctx context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
	return &api.EchoResponse{Message: req.Message}, nil
}

func (h *StdHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if e := recover(); e != nil {
			slog.Error("ServeHTTP", "recover", e)
		}
	}()
	if r.Method != http.MethodPost {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	s := Session{
		ClientConnInterface: h.ClientConnInterface,
	}
	ch := &channel{ReadCloser: r.Body, ResponseWriter: w}
	if err := s.interceptor(context.Background(), ch, ch); err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
}

func main() {
	client := proxy.Client{}
	if err := client.RegisterService("grpcx:50051", api.EchoService_ServiceDesc); err != nil {
		panic(err)
	}
	if err := http.ListenAndServe("", &StdHandler{ClientConnInterface: &client}); err != nil {
		panic(err)
	}
}
