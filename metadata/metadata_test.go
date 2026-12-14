package metadata

import (
	"context"
	"strings"
	"testing"
)

// TestPairsPanicsOnAnOddCount covers the documented misuse.
func TestPairsPanicsOnAnOddCount(t *testing.T) {
	odd := strings.Split("k", ",")
	defer func() {
		if recover() == nil {
			t.Error("Pairs with an odd count did not panic")
		}
	}()
	Pairs(odd...)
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

// TestCloneOfNilIsNil covers the nil case.
func TestCloneOfNilIsNil(t *testing.T) {
	var md MD
	if md.Clone() != nil {
		t.Error("Clone of a nil map returned a map")
	}
}

// TestAppendToContextPanicsOnAnOddCount covers the documented misuse.
func TestAppendToContextPanicsOnAnOddCount(t *testing.T) {
	odd := strings.Split("k", ",")
	defer func() {
		if recover() == nil {
			t.Error("AppendToContext with an odd count did not panic")
		}
	}()
	AppendToContext(context.Background(), odd...)
}
