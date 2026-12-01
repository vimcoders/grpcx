package transport

import (
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"
	"github.com/vimcoders/grpcx/status"

	"google.golang.org/grpc/codes"
)

// TestDefaultOptionsValues covers the package defaults: every field a call
// relies on is set, so no zero value reaches a deadline or a limit.
func TestDefaultOptionsValues(t *testing.T) {
	opt := DefaultOptions()

	if opt.maxStreams != defaultMaxStreams {
		t.Errorf("maxStreams = %d, want %d", opt.maxStreams, uint32(defaultMaxStreams))
	}
	if opt.timeout != defaultTimeout {
		t.Errorf("timeout = %v, want %v", opt.timeout, defaultTimeout)
	}
	if opt.readTimeout != defaultReadTimeout {
		t.Errorf("readTimeout = %v, want %v", opt.readTimeout, defaultReadTimeout)
	}
	if opt.writeTimeout != defaultWriteTimeout {
		t.Errorf("writeTimeout = %v, want %v", opt.writeTimeout, defaultWriteTimeout)
	}
	if opt.keepalive != defaultKeepalive {
		t.Errorf("keepalive = %v, want %v", opt.keepalive, defaultKeepalive)
	}
	if len(opt.registeredCodecs) != 0 {
		t.Errorf("registeredCodecs = %d entries, want none", len(opt.registeredCodecs))
	}
}

// TestDefaultOptionsIsAFreshValue covers the per-call construction: a server and
// a client each get their own registry, so registering on one never reaches the
// other.
func TestDefaultOptionsIsAFreshValue(t *testing.T) {
	a := DefaultOptions()
	b := DefaultOptions()

	a.RegisterCodec(&upperCodec{})
	if _, err := b.GetCodec("TEST-Upper"); err == nil {
		t.Fatal("a registration on one Options reached another")
	}
	if _, err := a.GetCodec("TEST-Upper"); err != nil {
		t.Fatalf("GetCodec on the registered Options: %v", err)
	}
}

// TestWithMaxStreamsFallsBackToTheDefault covers the zero fallback: a caller that
// passes no limit gets the package default, never a cap of zero, which is the
// closed marker Close writes.
func TestWithMaxStreamsFallsBackToTheDefault(t *testing.T) {
	opt := DefaultOptions()
	WithMaxStreams(0)(&opt)
	if opt.maxStreams != defaultMaxStreams {
		t.Errorf("maxStreams = %d, want the default %d", opt.maxStreams, uint32(defaultMaxStreams))
	}

	WithMaxStreams(4)(&opt)
	if opt.maxStreams != 4 {
		t.Errorf("maxStreams = %d, want 4", opt.maxStreams)
	}
}

// TestWithTimeoutFallsBackToTheDefault covers the same rule for the timeout the
// ping budget is capped by.
func TestWithTimeoutFallsBackToTheDefault(t *testing.T) {
	opt := DefaultOptions()
	WithTimeout(0)(&opt)
	if opt.timeout != defaultTimeout {
		t.Errorf("timeout = %v, want the default %v", opt.timeout, defaultTimeout)
	}

	WithTimeout(2 * time.Second)(&opt)
	if got := opt.Timeout(); got != 2*time.Second {
		t.Errorf("Timeout() = %v, want 2s", got)
	}
}

// TestWithTimeoutsFallBackToTheDefaults covers the two deadlines a channel arms:
// both replace a zero with their package default and keep a positive value as
// given.
func TestWithTimeoutsFallBackToTheDefaults(t *testing.T) {
	opt := DefaultOptions()

	WithReadTimeout(0)(&opt)
	WithWriteTimeout(0)(&opt)
	if opt.readTimeout != defaultReadTimeout || opt.writeTimeout != defaultWriteTimeout {
		t.Errorf("deadlines = %v/%v, want the defaults %v/%v",
			opt.readTimeout, opt.writeTimeout, defaultReadTimeout, defaultWriteTimeout)
	}

	WithReadTimeout(time.Second)(&opt)
	WithWriteTimeout(time.Second)(&opt)
	if opt.readTimeout != time.Second || opt.writeTimeout != time.Second {
		t.Errorf("deadlines = %v/%v, want 1s/1s", opt.readTimeout, opt.writeTimeout)
	}
}

// TestKeepaliveIsNotDerivedFromTheTimeout covers the getter: the idle period is
// the fixed package value whatever a caller set the timeout to, because the
// balancer relies on the period being shorter than the read deadline.
func TestKeepaliveIsNotDerivedFromTheTimeout(t *testing.T) {
	opt := DefaultOptions()
	WithTimeout(10 * time.Second)(&opt)

	if got := opt.Keepalive(); got != defaultKeepalive {
		t.Errorf("Keepalive() = %v, want %v", got, defaultKeepalive)
	}
}

// TestRegisterCodecWrapsTheEntry covers what the registry stores: an entry is
// wrapped so its bytes never come from the frame pool, and marshalling it yields
// an emptyBuffer.
func TestRegisterCodecWrapsTheEntry(t *testing.T) {
	opt := DefaultOptions()
	WithCodec(&upperCodec{})(&opt)

	codec, err := opt.GetCodec("TEST-Upper")
	if err != nil {
		t.Fatalf("GetCodec: %v", err)
	}
	b, err := codec.Marshal(&struct{}{})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, ok := b.(emptyBuffer); !ok {
		t.Errorf("buffer is %T, want emptyBuffer", b)
	}
	b.Free()
}

// TestGetCodecComparesTheSubtypeExactly covers the lookup: the comparison is
// exact, so the lowercased spelling the process-wide registry uses does not
// resolve an entry here.
func TestGetCodecComparesTheSubtypeExactly(t *testing.T) {
	opt := DefaultOptions()
	WithCodec(&upperCodec{})(&opt)

	if _, err := opt.GetCodec("TEST-Upper"); err != nil {
		t.Fatalf("GetCodec as registered: %v", err)
	}
	_, err := opt.GetCodec("test-upper")
	if err == nil {
		t.Fatal("GetCodec accepted a differently cased subtype")
	}
	if code := status.Code(err); code != codes.Unimplemented {
		t.Errorf("miss error code = %v, want Unimplemented", code)
	}
}

// TestGetCodecReturnsTheFirstMatch covers the duplicate rule: entries are
// appended, never deduplicated, and the first one under a name wins — which is
// why a caller entry registered under encoding.Name resolves before the built-in
// entry defaultCodec appends last.
func TestGetCodecReturnsTheFirstMatch(t *testing.T) {
	opt := DefaultOptions()
	WithCodec(&upperCodec{})(&opt)
	WithCodec(&failingCodec{})(&opt)

	codec, err := opt.GetCodec("TEST-Upper")
	if err != nil {
		t.Fatalf("GetCodec: %v", err)
	}
	// The first entry is the stub that succeeds; the second would refuse this
	// value, so a successful marshal proves the order.
	if _, err := codec.Marshal("anything"); err != nil {
		t.Fatalf("Marshal through the first entry: %v", err)
	}
	if len(opt.registeredCodecs) != 2 {
		t.Errorf("registry holds %d entries, want 2", len(opt.registeredCodecs))
	}
}

// TestDefaultCodecIsTheBuiltInEntry covers the entry DialContext and
// DefaultServerOptions append: it advertises encoding.Name and encodes proto
// messages.
func TestDefaultCodecIsTheBuiltInEntry(t *testing.T) {
	opt := DefaultOptions()
	codec := opt.defaultCodec()

	if got := codec.Name(); got != encoding.Name {
		t.Errorf("Name = %q, want %q", got, encoding.Name)
	}
	opt.registeredCodecs = append(opt.registeredCodecs, codec)
	if _, err := opt.GetCodec(encoding.Name); err != nil {
		t.Errorf("the built-in entry does not resolve under %q: %v", encoding.Name, err)
	}
}
