package client

import (
	"testing"
	"time"
)

// Samples are taken before the lock, so a call can arrive with one older than the stored sample.
func TestStatsKeepsTheNewerSample(t *testing.T) {
	statsMu.Lock()
	old := prevStats
	later := time.Now().Add(time.Hour)
	prevStats.at = later
	statsMu.Unlock()
	defer func() {
		statsMu.Lock()
		prevStats = old
		statsMu.Unlock()
	}()
	s := (Service{}).Stats()
	statsMu.Lock()
	defer statsMu.Unlock()
	if !prevStats.at.Equal(later) || s.CPU > 0 || s.DownKB != 0 || s.UpKB != 0 {
		t.Fatalf("stored sample at %v (want %v), stats %+v", prevStats.at, later, s)
	}
}
