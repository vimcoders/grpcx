package transport

import (
	"testing"
	"time"

	"github.com/vimcoders/grpcx/encoding"

	"google.golang.org/grpc/codes"
)

// TestDefaultOptionsCarryThePackageDefaults covers the zero value every
// constructor starts from: the package constants for every limit, batching off
// and an empty registry the caller side fills with the built-in entry.
func TestDefaultOptionsCarryThePackageDefaults(t *testing.T) {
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
		t.Errorf("bufsize = %d, want 0: batching is off by default", o.bufsize)
	}
	if len(o.registeredCodecs) != 0 {
		t.Errorf("registry holds %d entries, want 0", len(o.registeredCodecs))
	}
}

// TestWithMaxStreamsFallsBackOnZero covers the limit option: zero is replaced by
// the package default rather than stored as a "no cap" request, which is why zero
// is free to mean closed.
func TestWithMaxStreamsFallsBackOnZero(t *testing.T) {
	o := DefaultOptions()
	WithMaxStreams(0)(&o)
	if o.maxStreams != defaultMaxStreams {
		t.Errorf("maxStreams = %d, want the default %d", o.maxStreams, defaultMaxStreams)
	}
	WithMaxStreams(4)(&o)
	if o.maxStreams != 4 {
		t.Errorf("maxStreams = %d, want 4", o.maxStreams)
	}
}

// TestWithTimeoutFallsBackOnZero covers the per-request timeout option.
func TestWithTimeoutFallsBackOnZero(t *testing.T) {
	o := DefaultOptions()
	WithTimeout(0)(&o)
	if o.timeout != defaultTimeout {
		t.Errorf("timeout = %v, want %v", o.timeout, defaultTimeout)
	}
	WithTimeout(2 * time.Second)(&o)
	if o.timeout != 2*time.Second {
		t.Errorf("timeout = %v, want 2s", o.timeout)
	}
}

// TestWithReadTimeoutFallsBackOnZero covers the frame-read deadline option.
func TestWithReadTimeoutFallsBackOnZero(t *testing.T) {
	o := DefaultOptions()
	WithReadTimeout(0)(&o)
	if o.readTimeout != defaultReadTimeout {
		t.Errorf("readTimeout = %v, want %v", o.readTimeout, defaultReadTimeout)
	}
	WithReadTimeout(50 * time.Millisecond)(&o)
	if o.readTimeout != 50*time.Millisecond {
		t.Errorf("readTimeout = %v, want 50ms", o.readTimeout)
	}
}

// TestWithWriteTimeoutFallsBackOnZero covers the write deadline option.
func TestWithWriteTimeoutFallsBackOnZero(t *testing.T) {
	o := DefaultOptions()
	WithWriteTimeout(0)(&o)
	if o.writeTimeout != defaultWriteTimeout {
		t.Errorf("writeTimeout = %v, want %v", o.writeTimeout, defaultWriteTimeout)
	}
	WithWriteTimeout(50 * time.Millisecond)(&o)
	if o.writeTimeout != 50*time.Millisecond {
		t.Errorf("writeTimeout = %v, want 50ms", o.writeTimeout)
	}
}

// TestWithBufSizeStoresTheValueUnderTheCeiling covers the batching threshold:
// the value is stored as given up to the ceiling, and a negative value is stored
// too, so no byte count ever falls below it and Send never queues.
func TestWithBufSizeStoresTheValueUnderTheCeiling(t *testing.T) {
	o := DefaultOptions()
	WithBufSize(0)(&o)
	if o.bufsize != 0 {
		t.Errorf("bufsize = %d, want 0", o.bufsize)
	}
	WithBufSize(4096)(&o)
	if o.bufsize != 4096 {
		t.Errorf("bufsize = %d, want 4096", o.bufsize)
	}
	WithBufSize(defaultMaxBufSize * 2)(&o)
	if o.bufsize != defaultMaxBufSize {
		t.Errorf("bufsize = %d, want the ceiling %d", o.bufsize, defaultMaxBufSize)
	}
	WithBufSize(-8)(&o)
	if o.bufsize != -8 {
		t.Errorf("bufsize = %d, want -8 stored as given", o.bufsize)
	}
}

// TestRegisterCodecWrapsEveryEntry covers the wrapping rule: a caller's codec
// becomes an emptyCodec, so its bytes never come from the frame pool whatever
// the batching threshold.
func TestRegisterCodecWrapsEveryEntry(t *testing.T) {
	o := DefaultOptions()
	inner := &byteCodec{name: "custom", marshal: []byte{0x01}}
	o.RegisterCodec(inner)
	if len(o.registeredCodecs) != 1 {
		t.Fatalf("registry holds %d entries, want 1", len(o.registeredCodecs))
	}
	wrapped, ok := o.registeredCodecs[0].(*emptyCodec)
	if !ok {
		t.Fatalf("entry is %T, want *emptyCodec", o.registeredCodecs[0])
	}
	if wrapped.Codec != inner {
		t.Error("entry does not wrap the codec the caller registered")
	}
}

// TestWithCodecAppendsThroughRegisterCodec covers the option form of the same
// registration.
func TestWithCodecAppendsThroughRegisterCodec(t *testing.T) {
	o := DefaultOptions()
	WithCodec(&byteCodec{name: "custom"})(&o)
	if len(o.registeredCodecs) != 1 {
		t.Fatalf("registry holds %d entries, want 1", len(o.registeredCodecs))
	}
	if got := o.registeredCodecs[0].Name(); got != "custom" {
		t.Errorf("entry Name = %q, want custom", got)
	}
}

// TestGetCodecReturnsTheFirstMatch covers the linear lookup: duplicate names are
// not deduplicated on insert, so the first entry wins.
func TestGetCodecReturnsTheFirstMatch(t *testing.T) {
	o := DefaultOptions()
	o.RegisterCodec(&byteCodec{name: "dup", marshal: []byte{0x01}})
	o.RegisterCodec(&byteCodec{name: "dup", marshal: []byte{0x02}})
	c, err := o.GetCodec("dup")
	if err != nil {
		t.Fatalf("GetCodec: %v", err)
	}
	if c.Name() != "dup" {
		t.Errorf("Name = %q, want dup", c.Name())
	}
	b, err := c.Marshal(nil)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(b.ReadOnlyData()) != "\x01" {
		t.Errorf("bytes = %x, want 01: the first entry answers", b.ReadOnlyData())
	}
}

// TestGetCodecIsCaseSensitive covers the mismatch with the process-wide registry:
// the option registry compares names as given, so a header's spelling has to
// match the entry exactly.
func TestGetCodecIsCaseSensitive(t *testing.T) {
	o := DefaultOptions()
	o.RegisterCodec(&byteCodec{name: "proto"})
	if _, err := o.GetCodec("PROTO"); statusCode(err) != codes.Unimplemented {
		t.Errorf("GetCodec code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
}

// TestGetCodecMissReportsUnimplemented covers the failure the dispatchers
// propagate: a subtype this side does not have fails instead of silently
// decoding with another wire format.
func TestGetCodecMissReportsUnimplemented(t *testing.T) {
	o := DefaultOptions()
	c, err := o.GetCodec(encoding.Name)
	if statusCode(err) != codes.Unimplemented {
		t.Fatalf("GetCodec code = %v, want Unimplemented (err = %v)", statusCode(err), err)
	}
	if c != nil {
		t.Errorf("codec = %v, want nil on a miss", c)
	}
}

// TestDefaultCodecShapeFollowsTheBatchingThreshold covers the built-in entry: a
// pooled defaultCodec while batching is off, an unpooled emptyCodec over the
// encoding package's codec once the threshold is positive.
func TestDefaultCodecShapeFollowsTheBatchingThreshold(t *testing.T) {
	o := DefaultOptions()
	if _, ok := o.defaultCodec().(*defaultCodec); !ok {
		t.Errorf("entry is %T, want *defaultCodec with batching off", o.defaultCodec())
	}
	WithBufSize(1024)(&o)
	entry, ok := o.defaultCodec().(*emptyCodec)
	if !ok {
		t.Fatalf("entry is %T, want *emptyCodec with batching on", o.defaultCodec())
	}
	if got := entry.Name(); got != encoding.Name {
		t.Errorf("Name = %q, want %q", got, encoding.Name)
	}
}

// TestAccessorsReportTheStoredValues covers Keepalive and Timeout, the two values
// the balancer and Ping read.
func TestAccessorsReportTheStoredValues(t *testing.T) {
	o := DefaultOptions()
	if got := o.Keepalive(); got != defaultKeepalive {
		t.Errorf("Keepalive = %v, want %v", got, defaultKeepalive)
	}
	if got := o.Timeout(); got != defaultTimeout {
		t.Errorf("Timeout = %v, want %v", got, defaultTimeout)
	}
	WithTimeout(3 * time.Second)(&o)
	if got := o.Timeout(); got != 3*time.Second {
		t.Errorf("Timeout after WithTimeout = %v, want 3s", got)
	}
}
