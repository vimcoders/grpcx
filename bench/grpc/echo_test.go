package grpc_test

import (
	"context"
	"strings"
	"testing"

	"github.com/vimcoders/grpcx/generated/api"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

var (
	stdGRPCAddr = "grpc:50052"
)

func Benchmark1K(b *testing.B) {
	conn, err := grpc.NewClient(stdGRPCAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		b.Fatalf("dial failed: %v", err)
	}
	defer func() { _ = conn.Close() }()

	client := api.NewEchoServiceClient(conn)
	req := &api.EchoRequest{Message: strings.Repeat("a", 1024)}
	ctx := context.Background()
	// grpc.NewClient is lazy, so the first RPC also opens the HTTP/2 connection
	// (and its own HTTP/2 preface). Send one untimed call to keep the connect
	// cost out of the measurement; b.ResetTimer alone cannot, because it only
	// clears the clock.
	if _, err := client.Echo(ctx, req); err != nil {
		b.Fatalf("warmup echo failed: %v", err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, err := client.Echo(ctx, req)
			if err != nil {
				b.Errorf("echo call failed: %v", err)
			}
		}
	})
}

func Benchmark5K(b *testing.B) {
	conn, err := grpc.NewClient(stdGRPCAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		b.Fatalf("dial failed: %v", err)
	}
	defer func() { _ = conn.Close() }()

	client := api.NewEchoServiceClient(conn)
	req := &api.EchoRequest{Message: strings.Repeat("a", 5120)}
	ctx := context.Background()
	// grpc.NewClient is lazy, so the first RPC also opens the HTTP/2 connection
	// (and its own HTTP/2 preface). Send one untimed call to keep the connect
	// cost out of the measurement; b.ResetTimer alone cannot, because it only
	// clears the clock.
	if _, err := client.Echo(ctx, req); err != nil {
		b.Fatalf("warmup echo failed: %v", err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, err := client.Echo(ctx, req)
			if err != nil {
				b.Errorf("echo call failed: %v", err)
			}
		}
	})
}

func Benchmark1024K(b *testing.B) {
	conn, err := grpc.NewClient(stdGRPCAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		b.Fatalf("dial failed: %v", err)
	}
	defer func() { _ = conn.Close() }()

	client := api.NewEchoServiceClient(conn)
	req := &api.EchoRequest{Message: strings.Repeat("a", 1024*1024)}
	ctx := context.Background()
	// grpc.NewClient is lazy, so the first RPC also opens the HTTP/2 connection
	// (and its own HTTP/2 preface). Send one untimed call to keep the connect
	// cost out of the measurement; b.ResetTimer alone cannot, because it only
	// clears the clock.
	if _, err := client.Echo(ctx, req); err != nil {
		b.Fatalf("warmup echo failed: %v", err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, err := client.Echo(ctx, req)
			if err != nil {
				b.Errorf("echo call failed: %v", err)
			}
		}
	})
}
