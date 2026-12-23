package balancer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/mem"
	"github.com/vimcoders/grpcx/resolver"
	"github.com/vimcoders/grpcx/status"
	"github.com/vimcoders/grpcx/transport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// fakeRT stands in for one dialed backend and configures its health RPC result.
type fakeRT struct {
	pingErr error
	pings   int
	closes  int
}

func (f *fakeRT) RoundTrip(context.Context, string, []byte, ...transport.CallOption) (mem.Buffer, error) {
	return nil, status.Unimplemented.Err()
}

func (f *fakeRT) Invoke(_ context.Context, method string, _, _ any, _ ...grpc.CallOption) error {
	if method != api.HealthService_Ping_FullMethodName {
		return status.Unimplemented.Err()
	}
	f.pings++
	return f.pingErr
}

func (f *fakeRT) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Unimplemented.Err()
}

func (f *fakeRT) Close() error {
	f.closes++
	return nil
}

func newRoundRobin(rts ...transport.ClientConnInterface) *RoundRobin {
	return &RoundRobin{cc: rts}
}

func resolved(n int) []resolver.Address {
	addrs := make([]resolver.Address, n)
	for i := range addrs {
		addrs[i] = resolver.Address{Addr: "127.0.0.1:1", ServerName: "test"}
	}
	return addrs
}

func TestPickRotates(t *testing.T) {
	rts := []transport.ClientConnInterface{&fakeRT{}, &fakeRT{}, &fakeRT{}}
	rr := newRoundRobin(rts...)
	for _, want := range []int{1, 2, 0, 1} {
		rt, err := rr.Pick(context.Background(), PickInfo{})
		if err != nil {
			t.Fatalf("Pick: %v", err)
		}
		if rt != rts[want] {
			t.Errorf("picked %p, want rts[%d]", rt, want)
		}
	}
}

func TestPickReportsAnEmptyPool(t *testing.T) {
	rr := newRoundRobin()
	if _, err := rr.Pick(context.Background(), PickInfo{}); status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable", status.Code(err))
	}
}

func TestPingRetainsHealthyAndHealthUnawareBackends(t *testing.T) {
	healthy := &fakeRT{}
	unimplemented := &fakeRT{pingErr: status.Unimplemented.Err()}
	rr := newRoundRobin(healthy, unimplemented)
	rr.resolve = func(context.Context) ([]resolver.Address, error) { return resolved(2), nil }
	rr.dial = func(context.Context) (transport.ClientConnInterface, error) {
		t.Fatal("Ping dialed despite two retained backends")
		return nil, nil
	}
	if err := rr.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if len(rr.cc) != 2 || rr.cc[0] != healthy || rr.cc[1] != unimplemented {
		t.Errorf("pool = %v, want both original backends", rr.cc)
	}
	if healthy.pings != 1 || unimplemented.pings != 1 {
		t.Errorf("pings = %d/%d, want 1/1", healthy.pings, unimplemented.pings)
	}
}

func TestPingReplacesFailedBackendWithoutClosingIt(t *testing.T) {
	failed := &fakeRT{pingErr: status.Unavailable.Err()}
	replacement := &fakeRT{}
	rr := newRoundRobin(failed)
	rr.resolve = func(context.Context) ([]resolver.Address, error) { return resolved(1), nil }
	rr.dial = func(context.Context) (transport.ClientConnInterface, error) { return replacement, nil }
	if err := rr.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if len(rr.cc) != 1 || rr.cc[0] != replacement {
		t.Errorf("pool = %v, want replacement", rr.cc)
	}
	if failed.closes != 0 {
		t.Errorf("Ping closed dropped backend %d times", failed.closes)
	}
}

func TestPingStopsAtResolvedCount(t *testing.T) {
	first, second, surplus := &fakeRT{}, &fakeRT{}, &fakeRT{}
	rr := newRoundRobin(first, second, surplus)
	rr.resolve = func(context.Context) ([]resolver.Address, error) { return resolved(2), nil }
	rr.dial = func(context.Context) (transport.ClientConnInterface, error) {
		t.Fatal("dialed despite a full pool")
		return nil, nil
	}
	if err := rr.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if len(rr.cc) != 2 || rr.cc[0] != first || rr.cc[1] != second || surplus.closes != 0 {
		t.Errorf("pool/surplus closes = %v/%d", rr.cc, surplus.closes)
	}
}

func TestPingStopsAtDefaultLimit(t *testing.T) {
	rts := make([]transport.ClientConnInterface, defaultLimit+1)
	for i := range rts {
		rts[i] = &fakeRT{}
	}
	rr := newRoundRobin(rts...)
	rr.resolve = func(context.Context) ([]resolver.Address, error) { return resolved(defaultLimit + 1), nil }
	rr.dial = func(context.Context) (transport.ClientConnInterface, error) {
		t.Fatal("dialed beyond defaultLimit")
		return nil, nil
	}
	if err := rr.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if got := len(rr.cc); got != defaultLimit {
		t.Errorf("pool holds %d backends, want %d", got, defaultLimit)
	}
}

func TestPingDialsUpToResolvedCount(t *testing.T) {
	dials := 0
	rr := newRoundRobin()
	rr.resolve = func(context.Context) ([]resolver.Address, error) { return resolved(3), nil }
	rr.dial = func(context.Context) (transport.ClientConnInterface, error) {
		dials++
		return &fakeRT{}, nil
	}
	if err := rr.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if dials != 3 || len(rr.cc) != 3 {
		t.Errorf("dials/pool = %d/%d, want 3/3", dials, len(rr.cc))
	}
}

func TestPingToleratesFailedDial(t *testing.T) {
	rr := newRoundRobin()
	rr.resolve = func(context.Context) ([]resolver.Address, error) { return resolved(2), nil }
	rr.dial = func(context.Context) (transport.ClientConnInterface, error) { return nil, errors.New("boom") }
	if err := rr.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if got := len(rr.cc); got != 0 {
		t.Errorf("pool holds %d backends, want none", got)
	}
}

func TestPingResolveFailurePreservesPool(t *testing.T) {
	boom := errors.New("dns")
	existing := &fakeRT{}
	rr := newRoundRobin(existing)
	rr.resolve = func(context.Context) ([]resolver.Address, error) { return nil, boom }
	if err := rr.Ping(context.Background()); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
	if len(rr.cc) != 1 || rr.cc[0] != existing || existing.pings != 0 {
		t.Errorf("pool/pings = %v/%d, want unchanged", rr.cc, existing.pings)
	}
}

func TestCloseCancelsWithoutDrainingBackends(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	backend := &fakeRT{}
	rr := newRoundRobin(backend)
	rr.cancel = cancel
	if err := rr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel the balancer context")
	}
	if len(rr.cc) != 1 || backend.closes != 0 {
		t.Errorf("pool/backend closes = %d/%d, want 1/0", len(rr.cc), backend.closes)
	}
	if err := rr.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestKeepaliveStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rr := newRoundRobin()
	if err := rr.Keepalive(ctx); status.Code(err) != codes.Canceled {
		t.Errorf("Keepalive error = %v, want Canceled", err)
	}
}

func TestKeepaliveAppliesTransportOptions(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rr := newRoundRobin()
	if err := rr.Keepalive(ctx, transport.WithReadTimeout(time.Second)); status.Code(err) != codes.Canceled {
		t.Errorf("Keepalive error = %v, want Canceled", err)
	}
}

func TestBuildPingsBeforeReturning(t *testing.T) {
	backend := &fakeRT{}
	b := &rrBuilder{
		resolve: func(context.Context) ([]resolver.Address, error) { return resolved(1), nil },
		dial:    func(context.Context) (transport.ClientConnInterface, error) { return backend, nil },
	}
	p, err := b.Build(context.Background(), "test")
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.Pick(context.Background(), PickInfo{}); err != nil {
		t.Errorf("Pick after Build: %v", err)
	}
}

// syncLogBuffer makes keepalive termination observable without racing the
// logger's background goroutine.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestBuildFailsOnFirstResolve(t *testing.T) {
	boom := errors.New("no dns")
	b := &rrBuilder{
		resolve: func(context.Context) ([]resolver.Address, error) { return nil, boom },
		dial: func(context.Context) (transport.ClientConnInterface, error) {
			t.Fatal("Build dialed after the initial resolve failed")
			return nil, nil
		},
	}
	logs := &syncLogBuffer{}
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	picker, err := b.Build(context.Background(), "test")
	if picker != nil || !errors.Is(err, boom) {
		t.Fatalf("Build = %v/%v, want nil error wrapping %v", picker, err, boom)
	}
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(logs.String(), "balancer: keepalive exited") {
		if time.Now().After(deadline) {
			t.Fatal("Build returned without closing the keepalive loop")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
