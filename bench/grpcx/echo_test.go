package grpcx_test

import (
	"context"
	"strings"
	"testing"

	"github.com/vimcoders/grpcx/generated/api"

	"github.com/vimcoders/grpcx"
)

var (
	ttAddr = "grpcx:50051"
)

func Benchmark1K(b *testing.B) {
	// Every parallel worker shares this one transport connection.
	c, err := grpcx.Dial(ttAddr)
	if err != nil {
		b.Errorf("Dial failed: %v", err)
		return
	}
	defer c.Close()
	client := api.NewEchoServiceClient(c)
	req := &api.EchoRequest{Message: strings.Repeat("a", 1024)}
	ctx := context.Background()
	// Warm the connection state and the frame buffer pool before the clock
	// starts, so the first measured call is not paying for either.
	if _, err := client.Echo(ctx, req); err != nil {
		b.Fatalf("warmup echo failed: %v", err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := client.Echo(ctx, req); err != nil {
				b.Errorf("echo call failed: %v", err)
			}
		}
	})
}

func Benchmark5K(b *testing.B) {
	// Every parallel worker shares this one transport connection.
	c, err := grpcx.Dial(ttAddr)
	if err != nil {
		b.Errorf("Dial failed: %v", err)
		return
	}
	defer c.Close()
	client := api.NewEchoServiceClient(c)
	req := &api.EchoRequest{Message: strings.Repeat("a", 5120)}
	ctx := context.Background()
	// Warm the connection state and the frame buffer pool before the clock
	// starts, so the first measured call is not paying for either.
	if _, err := client.Echo(ctx, req); err != nil {
		b.Fatalf("warmup echo failed: %v", err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := client.Echo(ctx, req); err != nil {
				b.Errorf("echo call failed: %v", err)
			}
		}
	})
}

func Benchmark1024K(b *testing.B) {
	// Every parallel worker shares this one transport connection.
	c, err := grpcx.Dial(ttAddr)
	if err != nil {
		b.Errorf("Dial failed: %v", err)
		return
	}
	defer c.Close()
	client := api.NewEchoServiceClient(c)
	req := &api.EchoRequest{Message: strings.Repeat("a", 1024*1024)}
	ctx := context.Background()
	// Warm the connection state and the frame buffer pool before the clock
	// starts, so the first measured call is not paying for either.
	if _, err := client.Echo(ctx, req); err != nil {
		b.Fatalf("warmup echo failed: %v", err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := client.Echo(ctx, req); err != nil {
				b.Errorf("echo call failed: %v", err)
			}
		}
	})
}
