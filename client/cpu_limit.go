package client

import (
	"context"
	"fmt"
	"hash"
	"sync"
	"sync/atomic"
	"time"
)

// cpuLevels maps the Settings choice to the share of one core the sync may use.
var cpuLevels = map[string]int{"low": 25, "normal": 50, "high": 80}

// cpuPercent is the active limit. 100 means no limit.
var cpuPercent atomic.Int64

func init() { cpuPercent.Store(int64(cpuLevels["normal"])) }

// cpuDebt is the work done since the last pause, in nanoseconds.
var cpuDebt atomic.Int64

// cpuTurn lets one hasher at a time work and pause. Without it, the others would go on while one pauses.
var cpuTurn sync.Mutex

// hashPiece adds p to h within the CPU limit. Only the hashing counts as work: reading waits for the disk, and a disk
// that hangs must not hold up the other hashers.
func hashPiece(ctx context.Context, h hash.Hash, p []byte) {
	// Under a limit they take turns, so that all of them together stay within it.
	if cpuPercent.Load() < 100 {
		cpuTurn.Lock()
		defer cpuTurn.Unlock()
	}
	start := time.Now()
	h.Write(p)
	cpuPause(ctx, time.Since(start))
}

// cpuPause sleeps after `work` of CPU time so busy time stays near cpuPercent of wall time.
// A done ctx ends the sleep early.
// It collects 20 ms of work per sleep, over all files: a sleep takes at least about 1 ms, far longer than one chunk.
func cpuPause(ctx context.Context, work time.Duration) {
	p := int(cpuPercent.Load())
	if p <= 0 || p >= 100 || cpuDebt.Add(int64(work)) < int64(20*time.Millisecond) {
		return
	}
	work = time.Duration(cpuDebt.Swap(0))
	select {
	case <-ctx.Done():
	case <-time.After(work * time.Duration(100-p) / time.Duration(p)):
	}
}

func loadCPULevel() (string, error) {
	value, _, err := getSetting(context.Background(), "cpu_level")
	if err != nil {
		return "", err
	}
	if _, ok := cpuLevels[value]; !ok {
		return "normal", nil
	}
	return value, nil
}

func (Service) SetCPULevel(level string) error {
	if _, ok := cpuLevels[level]; !ok {
		return fmt.Errorf("unknown CPU level %q", level)
	}
	if err := setSetting(context.Background(), "cpu_level", level); err != nil {
		return err
	}
	desktop.Lock()
	desktop.cpuLevel = level
	desktop.Unlock()
	cpuPercent.Store(int64(cpuLevels[level]))
	return nil
}
