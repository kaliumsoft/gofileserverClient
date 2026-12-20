package main

import (
	"testing"
	"time"
)

func TestCPUPauseKeepsShare(t *testing.T) {
	defer func(p int64) { cpuPercent.Store(p) }(cpuPercent.Load())
	cpuPercent.Store(25)
	start := time.Now()
	cpuPause(20 * time.Millisecond)
	// 20ms of work at 25% share should wait about 60ms.
	if got := time.Since(start); got < 50*time.Millisecond {
		t.Fatalf("pause too short for 25%%: %s", got)
	}
}

func TestCPUPauseUnlimited(t *testing.T) {
	defer func(p int64) { cpuPercent.Store(p) }(cpuPercent.Load())
	cpuPercent.Store(100)
	start := time.Now()
	cpuPause(50 * time.Millisecond)
	if got := time.Since(start); got > 10*time.Millisecond {
		t.Fatalf("unlimited should not pause: %s", got)
	}
}
