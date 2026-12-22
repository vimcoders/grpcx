package balancer

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vimcoders/grpcx/generated/api"
	"github.com/vimcoders/grpcx/status"
	"github.com/vimcoders/grpcx/transport"
	"google.golang.org/grpc/codes"

	"github.com/vimcoders/grpcx/resolver"
)

const (
	// RoundRobinName is the name of round robin balancer.
	RoundRobinName = "round_robin"
	// defaultStep is the default step of round robin balancer.
	defaultStep  = 1
	defaultLimit = 1024
)

// rrBuilder is the builder of round robin balancer.
type rrBuilder struct {
	dial    func(context.Context) (transport.ClientConnInterface, error)
	resolve func(context.Context) ([]resolver.Address, error)
}

// Build starts an independent keepalive loop and runs the first Ping before
// returning the picker. If that resolve fails, Close cancels the keepalive loop
// and errors.Join preserves both the resolver error and any close error.
// The caller's ctx bounds only this initial health pass, not the loop's lifetime.
func (b *rrBuilder) Build(ctx context.Context, endpoint string, opts ...transport.Option) (Picker, error) {
	childCtx, cancel := context.WithCancel(context.Background())
	// Create a round robin balancer.
	var x = RoundRobin{
		dial:    b.dial,
		resolve: b.resolve,
		cancel:  cancel,
	}
	go func() {
		// Keepalive returns Canceled for an ordinary Close as well as resolver
		// failures during pod churn; both are recorded at debug level.
		if err := x.Keepalive(childCtx, opts...); err != nil {
			slog.Debug("balancer: keepalive exited", "endpoint", endpoint, "error", err)
		}
	}()
	if err := x.Ping(ctx); err != nil {
		return nil, errors.Join(err, x.Close())
	}
	// Return the round robin balancer.
	return &x, nil
}

// RoundRobin is a round robin balancer.
type RoundRobin struct {
	cc      []transport.ClientConnInterface
	step    atomic.Uint32
	dial    func(context.Context) (transport.ClientConnInterface, error)
	resolve func(context.Context) ([]resolver.Address, error)
	cancel  context.CancelFunc // Cancelled on close.
	sync.RWMutex
}

// Pick picks the next backend connection in round robin order, or reports
// Unavailable when every backend has been evicted.
func (rr *RoundRobin) Pick(_ context.Context, _ PickInfo) (transport.ClientConnInterface, error) {
	rr.RLock()
	defer rr.RUnlock()
	if len(rr.cc) == 0 {
		return nil, status.Unavailable.Err()
	}
	idx := rr.step.Add(defaultStep) % uint32(len(rr.cc))
	return rr.cc[idx], nil
}

// DialContext builds a round robin balancer for endpoint: it resolves the
// endpoint to the number of backends, dials one connection per backend and
// starts the keepalive loop. That loop runs on a context of its own, so Close —
// not the ctx passed here — ends it; ctx only bounds the resolve and the first
// health pass.
func DialContext(ctx context.Context, endpoint string, opts ...transport.Option) (Picker, error) {
	b := rrBuilder{
		dial: func(childCtx context.Context) (transport.ClientConnInterface, error) {
			return transport.DialContext(childCtx, endpoint, opts...)
		},
		resolve: func(childCtx context.Context) ([]resolver.Address, error) {
			resolver := resolver.GetResolver("dns")
			address, err := resolver.Resolve(childCtx, url.URL{Scheme: "dns", Host: endpoint})
			if err != nil {
				return nil, err
			}
			return address, nil
		},
	}
	p, err := b.Build(ctx, endpoint, opts...)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// Dial builds a Picker with no caller deadline, keeping one connection per
// address resolved from endpoint. Each transport dial still runs under the
// transport's default timeout. Pick decides which of those connections carries a
// call; the endpoint's own redundancy is the K8s Service in front of it.
func Dial(endpoint string, opts ...transport.Option) (Picker, error) {
	return DialContext(context.Background(), endpoint, opts...)
}

// Keepalive pings every backend once per keepalive period until ctx is canceled.
// A failed ping is logged at debug level: pods churn, and the ping itself drops
// the dead backend and dials a replacement.
func (rr *RoundRobin) Keepalive(ctx context.Context, opts ...transport.Option) error {
	defaultOptions := transport.DefaultOptions()
	for _, opt := range opts {
		opt(&defaultOptions)
	}
	ticker := time.NewTicker(defaultOptions.Keepalive())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return status.Canceled.Err()
		case <-ticker.C:
			// A failed ping is expected while pods churn: the connection that
			// answered it is replaced below. Report it at debug level only.
			if err := rr.Ping(ctx); err != nil {
				slog.Debug("balancer: keepalive ping failed", "error", err)
			}
		}
	}
}

// Ping re-resolves the endpoint, retains up to the resolved backend count,
// dials replacements for any shortfall, and publishes the resulting pool. A
// backend is retained when its health RPC succeeds or reports Unimplemented;
// other errors drop it. Failed replacement dials leave the pool short without
// failing the pass. Only resolver errors are returned. Dropped connections are
// not closed here; their own receive loops retain ownership of their lifetime.
func (rr *RoundRobin) Ping(ctx context.Context) error {
	ips, err := rr.resolve(ctx)
	if err != nil {
		return err
	}
	var ncc []transport.ClientConnInterface
	limit := min(len(ips), defaultLimit)
	// Keep every healthy or health-unaware backend within both the resolved
	// address count and defaultLimit. Unimplemented does not evict a backend;
	// other ping errors and surplus entries are dropped without being closed.
	for _, cc := range rr.clone() {
		hc := api.NewHealthServiceClient(cc)
		if _, err := hc.Ping(ctx, &api.PingRequest{}); err != nil && status.Code(err) != codes.Unimplemented {
			continue
		}
		if len(ncc) >= limit {
			continue
		}
		ncc = append(ncc, cc)
	}
	// Create new connections for any new addresses.
	for i := len(ncc); i < len(ips) && i < limit; i++ {
		cc, err := rr.dial(ctx)
		if err != nil {
			continue
		}
		ncc = append(ncc, cc)
	}
	rr.Lock()
	defer rr.Unlock()
	// Replace the backend list with the connections that survived.
	rr.cc = ncc
	return nil
}

func (rr *RoundRobin) clone() []transport.ClientConnInterface {
	rr.RLock()
	defer rr.RUnlock()
	return append([]transport.ClientConnInterface{}, rr.cc...)
}

// Close stops the balancer's keepalive loop by cancelling its context. It does
// not close or remove backend connections: their own receive loops continue
// until their connections end. Close is safe to call more than once and always
// returns nil.
func (rr *RoundRobin) Close() error {
	if rr.cancel != nil {
		rr.cancel()
	}
	return nil
}
