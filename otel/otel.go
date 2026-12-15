// Package otel connects grpcx metadata to OpenTelemetry propagation and provides
// unary client/server interceptors with optional rate limiting.
package otel

import (
	"context"

	"github.com/vimcoders/grpcx/metadata"
	"go.opentelemetry.io/otel/propagation"
)

// extract uses grpcx metadata as the propagation carrier. A context without
// metadata is returned unchanged; otherwise propagators extracts the remote
// trace context from the carrier and returns the derived context.
func extract(ctx context.Context, propagators propagation.TextMapPropagator) context.Context {
	md, ok := metadata.GetMetadata(ctx)
	if !ok {
		return ctx
	}
	return propagators.Extract(ctx, &md)
}

// inject writes the current trace context into grpcx metadata and returns a
// derived context carrying that map. Existing metadata is cloned before
// injection, so the parent context's map is not modified. A context without
// metadata receives a newly initialized map.
func inject(ctx context.Context, propagators propagation.TextMapPropagator) context.Context {
	if md, ok := metadata.GetMetadata(ctx); ok {
		m := md.Clone()
		propagators.Inject(ctx, &m)
		return metadata.WithMetadata(ctx, m)
	}
	md := make(metadata.MD)
	propagators.Inject(ctx, &md)
	return metadata.WithMetadata(ctx, md)
}
