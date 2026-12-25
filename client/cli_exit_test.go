package client

import "testing"

// A failed folder must make the CLI exit non-zero; a clean run must not.
func TestSyncFailuresExitStatus(t *testing.T) {
	ok := []SyncResult{{"a", "done: 1 file"}, {"b", "Paused"}}
	bad := []SyncResult{{"a", "done"}, {"b", syncFailedPrefix + "unexpected EOF"}}
	if n := syncFailures(ok); n != 0 || failedErr(n) != nil {
		t.Fatalf("clean run: failures=%d", n)
	}
	if n := syncFailures(bad); n != 1 || failedErr(n) == nil {
		t.Fatalf("failed run: failures=%d", n)
	}
	if n := syncFailures([]SyncResult{{"a", "3 files listed · 1 downloaded, 0 uploaded, 0 deleted, 0 conflicts, 1" + notSyncedSuffix}}); n != 1 {
		t.Fatalf("run that left a file out: failures=%d", n)
	}
	if syncFailures("not a result") != 0 {
		t.Fatal("non-SyncResult must count as zero")
	}
}
