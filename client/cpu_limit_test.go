package client

import (
	"context"
	"testing"
	"time"
)

func TestCPUPauseKeepsShare(t *testing.T) {
	defer func(p int64) { cpuPercent.Store(p) }(cpuPercent.Load())
	cpuPercent.Store(25)
	start := time.Now()
	cpuPause(t.Context(), 20*time.Millisecond)
	// 20ms of work at 25% share should wait about 60ms.
	if got := time.Since(start); got < 50*time.Millisecond {
		t.Fatalf("pause too short for 25%%: %s", got)
	}
}

// A sleep takes at least about 1 ms, so a pause after each small piece of work would limit far too much.
func TestCPUPauseCollectsSmallWork(t *testing.T) {
	defer func(p int64) { cpuPercent.Store(p) }(cpuPercent.Load())
	cpuPercent.Store(50)
	cpuDebt.Store(0)
	defer cpuDebt.Store(0)
	start := time.Now()
	for range 400 {
		cpuPause(t.Context(), 100*time.Microsecond)
	}
	// 40 ms of work at 50% should wait about 40 ms, not 400 times 1 ms.
	if got := time.Since(start); got < 35*time.Millisecond || got > 200*time.Millisecond {
		t.Fatalf("waited %s", got)
	}
}

func TestCPUPauseUnlimited(t *testing.T) {
	defer func(p int64) { cpuPercent.Store(p) }(cpuPercent.Load())
	cpuPercent.Store(100)
	start := time.Now()
	cpuPause(t.Context(), 50*time.Millisecond)
	if got := time.Since(start); got > 10*time.Millisecond {
		t.Fatalf("unlimited should not pause: %s", got)
	}
}

func TestCPUPauseEndsWhenCancelled(t *testing.T) {
	defer func(p int64) { cpuPercent.Store(p) }(cpuPercent.Load())
	cpuPercent.Store(25)
	cpuDebt.Store(0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	cpuPause(ctx, time.Second) // 3 s when not cancelled
	if got := time.Since(start); got > 500*time.Millisecond {
		t.Fatalf("cancelled pause took %s", got)
	}
}
