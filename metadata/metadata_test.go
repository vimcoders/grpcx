package metadata

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestParsePairsKeepsInputOrderAndCase(t *testing.T) {
	md, err := ParsePairs("Z-Key", "first", "A-Key", "second", "Z-Key", "last")
	if err != nil {
		t.Fatalf("ParsePairs: %v", err)
	}
	want := MD{"Z-Key", "first", "A-Key", "second", "Z-Key", "last"}
	if !slices.Equal(md, want) {
		t.Errorf("ParsePairs = %v, want %v", md, want)
	}
	if got := md.Get("Z-Key"); got != "first" {
		t.Errorf("Get(Z-Key) = %q, want first value", got)
	}
	if got := md.Get("z-key"); got != "" {
		t.Errorf("Get(z-key) = %q, want case-sensitive miss", got)
	}
}

func TestMDGetTreatsTrailingKeyAsMiss(t *testing.T) {
	md := MD{"k"}
	if got := md.Get("k"); got != "" {
		t.Errorf("Get(k) = %q, want empty for a value-less pair", got)
	}
}

func TestParsePairsAliasesInput(t *testing.T) {
	kv := []string{"k", "v"}
	md, err := ParsePairs(kv...)
	if err != nil {
		t.Fatalf("ParsePairs: %v", err)
	}
	kv[1] = "changed"
	if md.Get("k") != "changed" {
		t.Error("ParsePairs copied the input instead of aliasing it")
	}
}

func TestParsePairsRejectsOddCount(t *testing.T) {
	md, err := ParsePairs("k")
	if err == nil {
		t.Fatal("ParsePairs accepted an odd input count")
	}
	if md != nil {
		t.Errorf("ParsePairs returned %v with an error", md)
	}
}

func TestPairsPanicsOnOddCount(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Pairs accepted an odd input count")
		}
	}()
	_ = Pairs("k")
}

func TestMDGetReturnsFirstExactMatch(t *testing.T) {
	md := MD{"Key", "first", "other", "x", "Key", "last"}
	if got := md.Get("Key"); got != "first" {
		t.Errorf("Get(Key) = %q, want first", got)
	}
	if got := md.Get("key"); got != "" {
		t.Errorf("Get(key) = %q, want empty", got)
	}
	if got := md.Get("missing"); got != "" {
		t.Errorf("Get(missing) = %q, want empty", got)
	}
	var nilMD MD
	if got := nilMD.Get("Key"); got != "" {
		t.Errorf("nil MD Get = %q, want empty", got)
	}
}

func TestMDKeysDeduplicatesInFirstAppearanceOrder(t *testing.T) {
	md := MD{"b", "1", "a", "2", "b", "3"}
	if keys := md.Keys(); !slices.Equal(keys, []string{"b", "a"}) {
		t.Errorf("Keys = %v, want [b a]", keys)
	}
	var nilMD MD
	if keys := nilMD.Keys(); keys != nil {
		t.Errorf("nil MD Keys = %v, want nil", keys)
	}
}

func TestMDKeysReturnsIndependentSlice(t *testing.T) {
	md := MD{"k", "v"}
	keys := md.Keys()
	keys[0] = "changed"
	if md[0] != "k" {
		t.Error("mutating Keys result changed the MD")
	}
}

func TestMDCloneIsIndependent(t *testing.T) {
	md := MD{"k", "v"}
	clone := md.Clone()
	if !slices.Equal(clone, md) {
		t.Fatalf("Clone = %v, want %v", clone, md)
	}
	clone[0] = "changed"
	if md[0] != "k" {
		t.Error("mutating clone changed the original MD")
	}
}

func TestMDCloneOfNilIsEmptyButNonNil(t *testing.T) {
	var md MD
	clone := md.Clone()
	if clone == nil || len(clone) != 0 {
		t.Fatalf("Clone of nil = %v, want empty non-nil MD", clone)
	}
	if got := append(clone, "k", "v"); got.Get("k") != "v" {
		t.Errorf("appending to clone = %v", got)
	}
}

func TestMetadataContextRoundTrip(t *testing.T) {
	md := MD{"k", "v"}
	ctx := WithMetadata(context.Background(), md)
	got, ok := GetMetadata(ctx)
	if !ok || !slices.Equal(got, md) {
		t.Errorf("GetMetadata = %v/%v, want %v/true", got, ok, md)
	}
	if _, ok := GetMetadata(context.Background()); ok {
		t.Error("context without metadata reported present")
	}
}

func TestWithMetadataReportsNilAsPresent(t *testing.T) {
	ctx := WithMetadata(context.Background(), nil)
	md, ok := GetMetadata(ctx)
	if !ok {
		t.Fatal("nil MD was not reported present")
	}
	if md != nil {
		t.Errorf("GetMetadata = %v, want nil", md)
	}
}

func TestAppendToContextClonesExistingMetadata(t *testing.T) {
	parent := MD{"existing", "keep"}
	ctx := AppendToContext(WithMetadata(context.Background(), parent), "added", "value")
	md, ok := GetMetadata(ctx)
	if !ok {
		t.Fatal("appended context has no metadata")
	}
	if want := (MD{"existing", "keep", "added", "value"}); !slices.Equal(md, want) {
		t.Errorf("appended metadata = %v, want %v", md, want)
	}
	if parent.Get("added") != "" || len(parent) != 2 {
		t.Errorf("parent metadata was mutated: %v", parent)
	}
}

func TestAppendToContextWithoutMetadata(t *testing.T) {
	md, ok := GetMetadata(AppendToContext(context.Background(), "k", "v"))
	if !ok || md.Get("k") != "v" {
		t.Errorf("metadata = %v/%v, want k=v present", md, ok)
	}
}

func TestAppendToContextTreatsNilMetadataAsEmpty(t *testing.T) {
	ctx := AppendToContext(WithMetadata(context.Background(), nil), "k", "v")
	md, ok := GetMetadata(ctx)
	if !ok || md.Get("k") != "v" {
		t.Errorf("metadata = %v/%v, want k=v present", md, ok)
	}
}

func TestJoinConcatenatesInArgumentOrder(t *testing.T) {
	first := MD{"a", "1"}
	second := MD{"b", "2", "a", "3"}
	got := Join(first, second)
	if want := (MD{"a", "1", "b", "2", "a", "3"}); !slices.Equal(got, want) {
		t.Errorf("Join = %v, want %v", got, want)
	}
	if got.Get("a") != "1" {
		t.Errorf("Get(a) = %q, want the first value", got.Get("a"))
	}
	if keys := got.Keys(); !slices.Equal(keys, []string{"a", "b"}) {
		t.Errorf("Keys = %v, want a then b", keys)
	}
}

func TestJoinDoesNotAliasItsInputs(t *testing.T) {
	first := MD{"a", "1"}
	got := Join(first, nil, MD{"b", "2"})
	got[1] = "changed"
	got = append(got, "c", "3")
	if len(got) != 6 || got[4] != "c" || got[5] != "3" {
		t.Errorf("appended Join result = %v, want the appended pair last", got)
	}
	if first[1] != "1" || len(first) != 2 {
		t.Errorf("input metadata = %v, want it untouched", first)
	}
}

func TestJoinWithoutArgumentsIsEmptyButNonNil(t *testing.T) {
	got := Join()
	if got == nil {
		t.Fatal("Join() returned a nil MD")
	}
	if len(got) != 0 {
		t.Errorf("Join() = %v, want an empty MD", got)
	}
}

// oddPairs builds a one-element slice so the odd argument count is not a
// compile-time literal that linters flag.
func oddPairs() []string { return []string{"k"} }

func TestAppendToContextPanicsOnOddCount(t *testing.T) {
	parent := WithMetadata(context.Background(), MD{"existing", "keep"})
	cases := map[string]context.Context{
		"without metadata": context.Background(),
		"with metadata":    parent,
	}
	for name, ctx := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				recovered := recover()
				err, ok := recovered.(error)
				if !ok {
					t.Errorf("recover() = %v, want the error Pairs panics with", recovered)
					return
				}
				if !strings.Contains(err.Error(), "odd number of key/value inputs") {
					t.Errorf("panic = %v, want ParsePairs's odd-input error", err)
				}
			}()
			_ = AppendToContext(ctx, oddPairs()...)
		})
	}
	if md, ok := GetMetadata(parent); !ok || !slices.Equal(md, MD{"existing", "keep"}) {
		t.Errorf("parent metadata = %v/%v, want unchanged", md, ok)
	}
}
