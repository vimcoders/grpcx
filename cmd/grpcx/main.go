package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/vimcoders/grpcx"
	"github.com/vimcoders/grpcx/cmd/internal/stats"
	"github.com/vimcoders/grpcx/generated/api"
)

// StdHandler implements api.EchoServiceServer by echoing the request message.
type StdHandler struct {
	api.UnimplementedEchoServiceServer
}

// Echo returns the request message unchanged.
func (h *StdHandler) Echo(ctx context.Context, req *api.EchoRequest) (*api.EchoResponse, error) {
	return &api.EchoResponse{Message: req.Message}, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stats.Serve()
	var options []grpcx.ServerOption
	if stats.Enabled() {
		options = append(options, grpcx.UnaryServerInterceptor(stats.UnaryInterceptor()))
	}
	ttServer := grpcx.NewServer(options...)
	api.RegisterEchoServiceServer(ttServer, &StdHandler{})
	if err := ttServer.ListenAndServe(ctx, os.Getenv("PORT")); err != nil {
		panic(err)
	}
}
