package main

import (
	"testing"
	"time"
)

func TestComputeLatencyStats(t *testing.T) {
	samples := make([]time.Duration, 100)
	// Insert in reverse order to verify input slice is not mutated and sorting works.
	for i := 0; i < 100; i++ {
		samples[i] = time.Duration(100-i) * time.Millisecond
	}

	stats := ComputeLatencyStats(samples)
	if stats.Count != 100 {
		t.Fatalf("Count = %d, want 100", stats.Count)
	}
	if stats.Min != 1*time.Millisecond || stats.Max != 100*time.Millisecond {
		t.Fatalf("Min/Max = (%v, %v), want (1ms, 100ms)", stats.Min, stats.Max)
	}
	if stats.P50 != 50*time.Millisecond {
		t.Errorf("P50 = %v, want 50ms", stats.P50)
	}
	if stats.P95 != 95*time.Millisecond {
		t.Errorf("P95 = %v, want 95ms", stats.P95)
	}
	if stats.P99 != 99*time.Millisecond {
		t.Errorf("P99 = %v, want 99ms", stats.P99)
	}
	// Verify original slice order was preserved.
	if samples[0] != 100*time.Millisecond {
		t.Errorf("ComputeLatencyStats mutated caller slice")
	}
}

func TestComputeLatencyStats_Empty(t *testing.T) {
	stats := ComputeLatencyStats(nil)
	if stats.Count != 0 || stats.P95 != 0 {
		t.Fatalf("expected zero stats for empty input, got %+v", stats)
	}
}
