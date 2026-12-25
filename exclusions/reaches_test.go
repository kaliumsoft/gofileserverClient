package exclusions

import (
	"path"
	"testing"
)

// reaches must agree with matching the pattern against every path below the folder.
func TestReaches(t *testing.T) {
	folders := []string{"a", "b", "a/b", "b/a", "a/b/c", "ab"}
	for _, pattern := range []string{"a", "a/b", "a/b/c", "*/b", "a/*", "a*/b/c", "*/*/*", "[ab]/x", "b/a/?", "x"} {
		for _, folder := range folders {
			want := false
			for _, below := range []string{"a", "b", "c", "x", "b/c", "a/x", "b/a", "x/x"} {
				match, _ := path.Match(pattern, folder+"/"+below)
				want = want || match
			}
			if got := reaches(pattern, folder); got != want {
				t.Errorf("reaches(%q, %q) = %v, want %v", pattern, folder, got, want)
			}
		}
	}
}
