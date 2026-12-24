package server

import (
	"fmt"
	"testing"
	"time"
)

// TestLimiterBurstThenRefill: a bucket spends its burst, refuses, then
// refills at the configured rate.
func TestLimiterBurstThenRefill(t *testing.T) {
	l := newLimiter(100, 3) // 100/s so the test does not sleep long
	for i := 0; i < 3; i++ {
		if !l.allow("k") {
			t.Fatalf("attempt %d should be allowed", i)
		}
	}
	if l.allow("k") {
		t.Fatal("burst exhausted but call still allowed")
	}
	if !l.allow("other") {
		t.Fatal("keys must be independent")
	}
	// 100/s => one token every 10ms.
	l.mu.Lock()
	l.buckets["k"].last = l.buckets["k"].last.Add(-11e6)
	l.mu.Unlock()
	if !l.allow("k") {
		t.Fatal("bucket did not refill")
	}
}

// TestLimiterPrunesIdleBuckets keeps the map from growing forever.
func TestLimiterPrunesIdleBuckets(t *testing.T) {
	l := newLimiter(1, 1)
	for i := 0; i < 5000; i++ {
		l.allow(fmt.Sprint("key", i))
	}
	l.mu.Lock()
	stale := &bucket{tokens: 1, last: time.Now().Add(-time.Hour)}
	l.buckets["stale"] = stale
	l.mu.Unlock()
	l.allow("trigger") // crosses the 4096 threshold
	l.mu.Lock()
	_, kept := l.buckets["stale"]
	l.mu.Unlock()
	if kept {
		t.Fatal("idle bucket was not pruned")
	}
}
