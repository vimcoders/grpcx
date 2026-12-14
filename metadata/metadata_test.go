package metadata

import (
	"context"
	"slices"
	"testing"
)

func TestPairsNormalizesKeysAndKeepsLastValue(t *testing.T) {
	md := Pairs("User-Agent", "first", "Grpc-Custom", "reserved", "USER-AGENT", "last")
	if got := len(md); got != 2 {
		t.Fatalf("len(Pairs) = %d, want 2", got)
	}
	if got := md.Get("USER-agent"); got != "last" {
		t.Errorf("User-Agent = %q, want last", got)
	}
	if got := md.Get("GRPC-custom"); got != "reserved" {
		t.Errorf("Grpc-Custom = %q, want reserved", got)
	}
	if empty := Pairs(); empty == nil || len(empty) != 0 {
		t.Errorf("Pairs() = %#v, want a non-nil empty map", empty)
	}
}

// TestPairsPanicsOnAnOddCount covers the documented programmer misuse.
func TestPairsPanicsOnAnOddCount(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Pairs with an odd count did not panic")
		}
	}()
	Pairs("key")
}

// TestParsePairsRejectsAnOddCount covers malformed input: the caller receives
// an error and no partial map, and nothing panics.
func TestParsePairsRejectsAnOddCount(t *testing.T) {
	md, err := ParsePairs("key")
	if err == nil {
		t.Fatal("ParsePairs with an odd count returned no error")
	}
	if md != nil {
		t.Errorf("ParsePairs returned %v with the error, want nil", md)
	}
}

func TestGetReturnsEmptyForMissingAndStoredEmptyValues(t *testing.T) {
	md := MD{"empty": ""}
	if got := md.Get("EMPTY"); got != "" {
		t.Errorf("stored empty value = %q, want empty", got)
	}
	if got := md.Get("missing"); got != "" {
		t.Errorf("missing value = %q, want empty", got)
	}
	if _, ok := md["empty"]; !ok {
		t.Error("direct map lookup must distinguish a stored empty value")
	}
	if _, ok := md["missing"]; ok {
		t.Error("missing key unexpectedly exists")
	}
}

func TestCloneOfNilReturnsInitializedEmptyMap(t *testing.T) {
	var md MD
	clone := md.Clone()
	if clone == nil {
		t.Fatal("Clone of a nil map returned nil")
	}
	if len(clone) != 0 {
		t.Errorf("Clone of nil has %d entries, want 0", len(clone))
	}
	clone.Set("Writable", "yes")
	if clone.Get("writable") != "yes" {
		t.Error("Clone of nil is not writable")
	}
}

func TestCloneHasIndependentMapStorage(t *testing.T) {
	original := Pairs("Key", "original")
	clone := original.Clone()
	clone.Set("Key", "clone")
	clone.Set("Extra", "new")
	if got := original.Get("key"); got != "original" {
		t.Errorf("original key = %q after cloning writes, want original", got)
	}
	if _, ok := original["extra"]; ok {
		t.Error("writing the clone added a key to the original map")
	}
}

func TestMetadataContextStoresTheSameMap(t *testing.T) {
	if md, ok := GetMetadata(context.Background()); ok || md != nil {
		t.Errorf("GetMetadata(empty) = %v, %v, want nil, false", md, ok)
	}

	original := Pairs("Key", "value")
	ctx := WithMetadata(context.Background(), original)
	got, ok := GetMetadata(ctx)
	if !ok {
		t.Fatal("GetMetadata did not find attached metadata")
	}
	got.Set("Shared", "yes")
	if original.Get("shared") != "yes" {
		t.Error("WithMetadata copied the map instead of preserving shared storage")
	}

	var nilMD MD
	got, ok = GetMetadata(WithMetadata(context.Background(), nilMD))
	if !ok || got != nil {
		t.Errorf("GetMetadata(nil MD) = %v, %v, want nil, true", got, ok)
	}
}

func TestAppendToContextWithoutMetadataAllocatesMap(t *testing.T) {
	parent := context.Background()
	child := AppendToContext(parent, "User-Key", "one", "USER-KEY", "two")
	md, ok := GetMetadata(child)
	if !ok {
		t.Fatal("derived context has no metadata")
	}
	if len(md) != 1 || md.Get("user-key") != "two" {
		t.Errorf("metadata = %v, want one normalized key with the last value", md)
	}
	if _, ok := GetMetadata(parent); ok {
		t.Error("appending without metadata changed the parent context")
	}
}

func TestAppendToContextClonesExistingMap(t *testing.T) {
	parentMD := Pairs("Existing", "value", "Replace", "old")
	parent := WithMetadata(context.Background(), parentMD)
	child := AppendToContext(parent, "Added", "new", "REPLACE", "new")

	childMD, ok := GetMetadata(child)
	if !ok {
		t.Fatal("derived context has no metadata")
	}
	if got := childMD.Get("existing"); got != "value" {
		t.Errorf("child Existing = %q, want value", got)
	}
	if got := childMD.Get("added"); got != "new" {
		t.Errorf("child Added = %q, want new", got)
	}
	if got := childMD.Get("replace"); got != "new" {
		t.Errorf("child Replace = %q, want last value", got)
	}
	if got := parentMD.Get("added"); got != "" {
		t.Errorf("parent Added = %q, want no inherited write", got)
	}
	if got := parentMD.Get("replace"); got != "old" {
		t.Errorf("parent Replace = %q, want old", got)
	}
	childMD.Set("Child-Write", "isolated")
	if got := parentMD.Get("child-write"); got != "" {
		t.Errorf("parent Child-Write = %q, want isolated map write", got)
	}
}

// TestAppendToContextPanicsOnAnOddCount covers validation before any map write.
func TestAppendToContextPanicsOnAnOddCount(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("AppendToContext with an odd count did not panic")
		}
	}()
	AppendToContext(context.Background(), "key") //nolint:staticcheck // Intentionally test an odd argument count.
}

func TestAppendToContextTreatsPresentNilMapAsEmpty(t *testing.T) {
	parent := WithMetadata(context.Background(), nil)
	child := AppendToContext(parent, "Key", "value")
	md, ok := GetMetadata(child)
	if !ok || md == nil {
		t.Fatalf("GetMetadata(child) = %v, %v, want initialized map", md, ok)
	}
	if got := md.Get("key"); got != "value" {
		t.Errorf("Key = %q, want value", got)
	}
	parentMD, ok := GetMetadata(parent)
	if !ok || parentMD != nil {
		t.Errorf("parent metadata = %v, %v, want present nil MD", parentMD, ok)
	}
}

func TestSetOnNilMapPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Set on a nil MD did not panic")
		}
	}()
	var md MD
	md.Set("key", "value")
}

func TestSetNormalizesKeysAndKeysUsesMapOrder(t *testing.T) {
	md := make(MD)
	md.Set("User-Key", "first")
	md.Set("USER-KEY", "second")
	md.Set("Other", "value")
	if len(md) != 2 || md.Get("user-key") != "second" {
		t.Errorf("Set produced %v, want normalized replacement", md)
	}
	keys := md.Keys()
	slices.Sort(keys)
	want := []string{"other", "user-key"}
	if !slices.Equal(keys, want) {
		t.Errorf("Keys = %v, want %v after sorting", keys, want)
	}
}
