package transport

import (
	"context"

	"github.com/vimcoders/grpcx/generated/api"
)

// defaultHealthHandler implements the transport's built-in health endpoint.
type defaultHealthHandler struct {
	api.HealthServiceServer
}

// Ping returns an empty successful response without invoking application code.
func (d *defaultHealthHandler) Ping(ctx context.Context, in *api.PingRequest) (*api.PingResponse, error) {
	return &api.PingResponse{}, nil
}
