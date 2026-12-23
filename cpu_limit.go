package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// cpuPause sleeps after `work` of CPU time so busy time stays near cpuPercent of wall time.
// It collects 20 ms of work per sleep, over all files: a sleep takes at least about 1 ms, far longer than one chunk.
// shortcut: parallel syncs share one budget, so each of them can still use the full share; upgrade to a limit per process if that matters.
func cpuPause(work time.Duration) {
	p := int(cpuPercent.Load())
	if p <= 0 || p >= 100 || cpuDebt.Add(int64(work)) < int64(20*time.Millisecond) {
		return
	}
	work = time.Duration(cpuDebt.Swap(0))
	time.Sleep(work * time.Duration(100-p) / time.Duration(p))
}

func loadCPULevel() (string, error) {
	ctx := context.Background()
	db, err := openDB(ctx)
	if err != nil {
		return "", err
	}
	defer db.Close()
	var value string
	err = db.QueryRowContext(ctx, "SELECT value FROM registry_state WHERE key='cpu_level'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "normal", nil
	}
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
	ctx := context.Background()
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, "INSERT OR REPLACE INTO registry_state(key,value) VALUES('cpu_level',?)", level); err != nil {
		return err
	}
	desktop.Lock()
	desktop.cpuLevel = level
	desktop.Unlock()
	cpuPercent.Store(int64(cpuLevels[level]))
	return nil
}
