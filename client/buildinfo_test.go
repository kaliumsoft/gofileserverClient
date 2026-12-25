package client

import "testing"

func TestBuildInfo(t *testing.T) {
	old := commit
	defer func() { commit = old }()
	// A test binary records no VCS revision.
	commit = ""
	if got := (Service{}).BuildInfo(); got.Version == "" || got.Commit != "unknown" || got.Date == "" {
		t.Fatalf("without link-time values: %+v", got)
	}
	commit = "abc1234"
	if got := (Service{}).BuildInfo().Commit; got != "abc1234" {
		t.Fatalf("commit = %q, want the link-time value", got)
	}
}
