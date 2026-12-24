package jitter

import (
	"testing"
	"time"
)

func TestFloat64StaysInRangeAndVaries(t *testing.T) {
	seen := map[float64]struct{}{}
	for i := 0; i < 1000; i++ {
		sample := Float64()
		if sample < 0 || sample >= 1 {
			t.Fatalf("sample %v is outside [0, 1)", sample)
		}
		seen[sample] = struct{}{}
	}
	if len(seen) < 990 {
		t.Fatalf("only %d distinct samples in 1000 draws", len(seen))
	}
}

func TestUpToBounds(t *testing.T) {
	for _, max := range []time.Duration{0, -time.Second} {
		if got := UpTo(max); got != 0 {
			t.Fatalf("UpTo(%s) = %s, want 0", max, got)
		}
	}
	for i := 0; i < 1000; i++ {
		if got := UpTo(time.Second); got < 0 || got >= time.Second {
			t.Fatalf("UpTo(1s) = %s", got)
		}
	}
}
