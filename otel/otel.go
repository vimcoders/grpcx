package otel

import (
	"context"

	"github.com/vimcoders/grpcx/metadata"
	"go.opentelemetry.io/otel/propagation"
)

func extract(ctx context.Context, propagators propagation.TextMapPropagator) context.Context {
	md, ok := metadata.GetMetadata(ctx)
	if !ok {
		return ctx
	}
	return propagators.Extract(ctx, &md)
}

func inject(ctx context.Context, propagators propagation.TextMapPropagator) context.Context {
	md := make(metadata.MD)
	propagators.Inject(ctx, &md)
	return metadata.WithMetadata(ctx, md)
}
