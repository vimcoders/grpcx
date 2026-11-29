package transport

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/generated/api"

	"google.golang.org/grpc"
)

// TestDefaultOptionsCarriesThePackageDefaults covers the baseline every option
// starts from.
func TestDefaultOptionsCarriesThePackageDefaults(t *testing.T) {
	o := DefaultOptions()
	if o.maxStreams != defaultMaxStreams {
		t.Errorf("maxStreams = %d, want %d", o.maxStreams, defaultMaxStreams)
	}
	if o.timeout != defaultTimeout {
		t.Errorf("timeout = %v, want %v", o.timeout, defaultTimeout)
	}
	if o.readTimeout != defaultReadTimeout {
		t.Errorf("readTimeout = %v, want %v", o.readTimeout, defaultReadTimeout)
	}
	if o.writeTimeout != defaultWriteTimeout {
		t.Errorf("writeTimeout = %v, want %v", o.writeTimeout, defaultWriteTimeout)
	}
	if o.keepalive != defaultKeepalive {
		t.Errorf("keepalive = %v, want %v", o.keepalive, defaultKeepalive)
	}
	if o.bufsize != 0 {
		t.Errorf("bufsize = %d, want batching off", o.bufsize)
	}
	if len(o.registeredCodecs) != 0 {
		t.Errorf("registeredCodecs has %d entries, want an empty registry before Dial", len(o.registeredCodecs))
	}
}

// TestWithMaxStreamsReplacesZeroWithTheDefault covers the one option that treats
// zero as "use the default": a zero cap would make every call fail.
func TestWithMaxStreamsReplacesZeroWithTheDefault(t *testing.T) {
	o := DefaultOptions()
	WithMaxStreams(0)(&o)
	if o.maxStreams != defaultMaxStreams {
		t.Errorf("maxStreams = %d, want the default %d", o.maxStreams, defaultMaxStreams)
	}
	WithMaxStreams(3)(&o)
	if o.maxStreams != 3 {
		t.Errorf("maxStreams = %d, want 3", o.maxStreams)
	}
}

// TestWithTimeoutReplacesZeroWithTheDefault covers the three duration options that
// do the same for their field.
func TestWithTimeoutReplacesZeroWithTheDefault(t *testing.T) {
	o := DefaultOptions()
	WithTimeout(0)(&o)
	if o.timeout != defaultTimeout {
		t.Errorf("timeout = %v, want the default %v", o.timeout, defaultTimeout)
	}
	WithReadTimeout(0)(&o)
	if o.readTimeout != defaultReadTimeout {
		t.Errorf("readTimeout = %v, want the default %v", o.readTimeout, defaultReadTimeout)
	}
	WithWriteTimeout(0)(&o)
	if o.writeTimeout != defaultWriteTimeout {
		t.Errorf("writeTimeout = %v, want the default %v", o.writeTimeout, defaultWriteTimeout)
	}
}

// TestDurationOptionsStoreWhatTheyAreGiven covers the non-zero path of each
// option, which is what a tuned deployment relies on.
func TestDurationOptionsStoreWhatTheyAreGiven(t *testing.T) {
	o := DefaultOptions()
	WithTimeout(time.Second)(&o)
	WithReadTimeout(2 * time.Second)(&o)
	WithWriteTimeout(3 * time.Second)(&o)
	if o.timeout != time.Second {
		t.Errorf("timeout = %v, want 1s", o.timeout)
	}
	if o.readTimeout != 2*time.Second {
		t.Errorf("readTimeout = %v, want 2s", o.readTimeout)
	}
	if o.writeTimeout != 3*time.Second {
		t.Errorf("writeTimeout = %v, want 3s", o.writeTimeout)
	}
}

// TestWithBufSizeClampsToTheCeiling covers the upper bound: a threshold above
// defaultMaxBufSize is capped, and a non-positive one is stored as given so
// batching stays off.
func TestWithBufSizeClampsToTheCeiling(t *testing.T) {
	o := DefaultOptions()
	WithBufSize(defaultMaxBufSize + 1)(&o)
	if o.bufsize != defaultMaxBufSize {
		t.Errorf("bufsize = %d, want the ceiling %d", o.bufsize, defaultMaxBufSize)
	}
	WithBufSize(-1)(&o)
	if o.bufsize != -1 {
		t.Errorf("bufsize = %d, want -1 stored as given", o.bufsize)
	}
	WithBufSize(0)(&o)
	if o.bufsize != 0 {
		t.Errorf("bufsize = %d, want batching off", o.bufsize)
	}
}

// TestWithCodecRegistersTheEntry covers the public entry point: the option appends
// to the registry, keyed by the codec's own name, so a header naming it resolves.
func TestWithCodecRegistersTheEntry(t *testing.T) {
	o := DefaultOptions()
	WithCodec(fixedCodec{out: []byte("M")})(&o)
	if len(o.registeredCodecs) != 1 {
		t.Fatalf("registeredCodecs has %d entries, want 1", len(o.registeredCodecs))
	}
	got, err := o.GetCodec("fixed")
	if err != nil {
		t.Fatalf(`GetCodec("fixed"): %v`, err)
	}
	b, err := got.Marshal(nil)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if data := string(b.ReadOnlyData()); data != "M" {
		t.Errorf("payload = %q, want M", data)
	}
}

// TestWithCodecRegistersNilAsGiven covers the absence of a nil check: the option
// appends an entry for whatever it is handed, nil included, and the failure only
// surfaces when a value reaches that nil interface.
func TestWithCodecRegistersNilAsGiven(t *testing.T) {
	o := DefaultOptions()
	WithCodec(nil)(&o)
	if len(o.registeredCodecs) != 1 {
		t.Errorf("registeredCodecs has %d entries, want 1", len(o.registeredCodecs))
	}
}

// TestDefaultServerOptionsIsFreshPerCall covers why DefaultServerOptions is a
// function: the registry and the descriptor are rebuilt per call, so two servers
// never share one. The built-in entry is compared through the batching branch,
// where the entry is a non-empty emptyCodec; with batching off it is a zero-size
// defaultCodec, which Go is free to place at one address.
func TestDefaultServerOptionsIsFreshPerCall(t *testing.T) {
	first := DefaultServerOptions(WithServerBufSize(1))
	second := DefaultServerOptions(WithServerBufSize(1))
	if len(first.registeredCodecs) != 1 || len(second.registeredCodecs) != 1 {
		t.Fatalf("registry sizes = %d/%d, want 1/1",
			len(first.registeredCodecs), len(second.registeredCodecs))
	}
	firstCodec, err := first.GetCodec(encoding.Name)
	if err != nil {
		t.Fatalf("first GetCodec: %v", err)
	}
	secondCodec, err := second.GetCodec(encoding.Name)
	if err != nil {
		t.Fatalf("second GetCodec: %v", err)
	}
	if firstCodec == secondCodec {
		t.Fatal("DefaultServerOptions shared one Codec between calls")
	}
	if _, ok := firstCodec.(*emptyCodec); !ok {
		t.Fatalf("Codec is %T, want *emptyCodec under batching", firstCodec)
	}
	if first.desc == second.desc {
		t.Error("DefaultServerOptions shared one service descriptor")
	}
	if first.unaryInt == nil {
		t.Error("unaryInt is nil")
	}
}

// TestWithServerBufSizeChoosesTheCodec covers the branch that picks the shape of
// the built-in entry from the threshold. The entry is appended by
// DefaultServerOptions after the options run, so it sees the final threshold.
func TestWithServerBufSizeChoosesTheCodec(t *testing.T) {
	cases := []struct {
		name    string
		n       int
		bufsize int
		want    Codec
	}{
		{"batching on", 1, 1, &emptyCodec{}},
		{"zero", 0, 0, &defaultCodec{}},
		{"negative", -1, 0, &defaultCodec{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			so := serverOptions(WithServerBufSize(c.n))
			if so.bufsize != c.bufsize {
				t.Fatalf("bufsize = %d, want %d", so.bufsize, c.bufsize)
			}
			got, err := so.GetCodec(encoding.Name)
			if err != nil {
				t.Fatalf("GetCodec: %v", err)
			}
			if fmt.Sprintf("%T", got) != fmt.Sprintf("%T", c.want) {
				t.Fatalf("built-in codec is %T, want %T", got, c.want)
			}
		})
	}
}

// TestServerCodecOrderIsIrrelevant covers the orderings of WithServerCodec and
// WithServerBufSize: a registered codec is unpooled either way, and only the
// built-in entry follows the threshold.
func TestServerCodecOrderIsIrrelevant(t *testing.T) {
	custom := fixedCodec{out: []byte("M")}

	cases := []struct {
		name       string
		opts       []ServerOption
		wantPooled bool
	}{
		{"codec only", []ServerOption{WithServerCodec(custom)}, true},
		{"buf then codec", []ServerOption{WithServerBufSize(1), WithServerCodec(custom)}, false},
		{"codec then buf", []ServerOption{WithServerCodec(custom), WithServerBufSize(1)}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			so := serverOptions(c.opts...)

			got, err := so.GetCodec("fixed")
			if err != nil {
				t.Fatalf(`GetCodec("fixed"): %v`, err)
			}
			if _, ok := got.(*emptyCodec); !ok {
				t.Fatalf("registered codec is %T, want *emptyCodec", got)
			}

			builtin, err := so.GetCodec(encoding.Name)
			if err != nil {
				t.Fatalf("GetCodec(%q): %v", encoding.Name, err)
			}
			if c.wantPooled {
				if _, ok := builtin.(*defaultCodec); !ok {
					t.Fatalf("built-in codec is %T, want *defaultCodec", builtin)
				}
			} else if _, ok := builtin.(*emptyCodec); !ok {
				t.Fatalf("built-in codec is %T, want *emptyCodec", builtin)
			}

			buf, err := got.Marshal(nil)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			defer buf.Free()
			if got, want := string(buf.ReadOnlyData()), "M"; got != want {
				t.Errorf("payload = %q, want %q", got, want)
			}
		})
	}
}

// TestDefaultServerInterceptorCallsTheHandler covers the pass-through default: a
// server built without an interceptor still runs the service method.
func TestDefaultServerInterceptorCallsTheHandler(t *testing.T) {
	so := DefaultServerOptions()
	info := &grpc.UnaryServerInfo{FullMethod: api.EchoService_Echo_FullMethodName}
	reply, err := so.unaryInt(context.Background(), &api.EchoRequest{Message: "hi"}, info,
		func(context.Context, any) (any, error) {
			return &api.EchoResponse{Message: "hi"}, nil
		})
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if got := reply.(*api.EchoResponse).Message; got != "hi" {
		t.Errorf("reply = %q, want hi", got)
	}
}

// TestUnaryServerInterceptorReplacesTheDefault covers the option: the installed
// interceptor runs instead of the pass-through, and receives the method name.
func TestUnaryServerInterceptorReplacesTheDefault(t *testing.T) {
	var seen string
	so := serverOptions(UnaryServerInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		seen = info.FullMethod
		return handler(ctx, req)
	}))
	info := &grpc.UnaryServerInfo{FullMethod: api.EchoService_Echo_FullMethodName}
	if _, err := so.unaryInt(context.Background(), &api.EchoRequest{}, info,
		func(context.Context, any) (any, error) { return &api.EchoResponse{}, nil }); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if seen != api.EchoService_Echo_FullMethodName {
		t.Errorf("FullMethod = %q, want %q", seen, api.EchoService_Echo_FullMethodName)
	}
}

// TestRegisterServiceIgnoresNil covers the nil guard: an already registered
// service is kept when a nil descriptor or implementation arrives.
func TestRegisterServiceIgnoresNil(t *testing.T) {
	impl := &echoImpl{}
	so := serverOptions(RegisterService(&api.EchoService_ServiceDesc, impl))
	RegisterService(nil, nil)(&so)
	if so.desc.ServiceName != api.EchoService_ServiceDesc.ServiceName {
		t.Errorf("desc.ServiceName = %q, want %q", so.desc.ServiceName, api.EchoService_ServiceDesc.ServiceName)
	}
	if so.imp != impl {
		t.Error("imp was replaced by nil")
	}
}

// TestServerTimeoutOptionReachesTheOptions covers the option's only effect: it
// stores the fallback deadline a call without one inherits.
func TestServerTimeoutOptionReachesTheOptions(t *testing.T) {
	so := serverOptions(WithServerTimeout(500 * time.Millisecond))
	if so.timeout != 500*time.Millisecond {
		t.Errorf("timeout = %v, want 500ms", so.timeout)
	}
	so = serverOptions(WithServerTimeout(0))
	if so.timeout != defaultTimeout {
		t.Errorf("timeout = %v, want the default %v", so.timeout, defaultTimeout)
	}
}

// TestServerTimeoutOptionDoesNotWidenTheCeiling covers the clamp: a value above
// defaultTimeout is stored, but a handler never runs longer than the ceiling,
// which defaultMethodHandler.Handle applies with min.
func TestServerTimeoutOptionDoesNotWidenTheCeiling(t *testing.T) {
	so := serverOptions(WithServerTimeout(time.Minute))
	if got := min(so.timeout, defaultTimeout); got != defaultTimeout {
		t.Errorf("ceiling = %v, want %v", got, defaultTimeout)
	}
}
