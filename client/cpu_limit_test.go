package client

import (
	"context"
	"crypto/sha256"
	"hash"
	"os"
	"path/filepath"
	"sync"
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

// slowHash stands for a slow processor: each piece is 10 ms of work.
type slowHash struct{ hash.Hash }

func (h slowHash) Write(p []byte) (int, error) {
	time.Sleep(10 * time.Millisecond)
	return h.Hash.Write(p)
}

func TestCPUShareHoldsWithSeveralReaders(t *testing.T) {
	defer func(p int64) { cpuPercent.Store(p) }(cpuPercent.Load())
	cpuPercent.Store(50)
	cpuDebt.Store(0)
	defer cpuDebt.Store(0)
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, make([]byte, 4*64*1024), 0600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := fileSum(t.Context(), p, slowHash{sha256.New()}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	// 4 readers with 5 pieces each are 200 ms of work, so 400 ms at 50%.
	if got := time.Since(start); got < 350*time.Millisecond {
		t.Fatalf("too fast for 50%%: %s", got)
	}
}
