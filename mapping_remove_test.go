package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestOverlapsAny(t *testing.T) {
	remaining := []string{"/data/photos", "/data/docs/work"}
	cases := map[string]bool{
		"/data/photos":      true,  // same folder
		"/data":             true,  // contains a remaining folder
		"/data/photos/2024": true,  // inside a remaining folder
		"/data/docs":        true,  // contains a remaining folder
		"/data/photos-old":  false, // prefix only, not a path parent
		"/data/music":       false,
	}
	for folder, want := range cases {
		if got := overlapsAny(folder, remaining); got != want {
			t.Errorf("overlapsAny(%q) = %v, want %v", folder, got, want)
		}
	}
}

func TestUnselectedLocal(t *testing.T) {
	local := t.TempDir()
	for _, d := range []string{"a/b", "c", "d"} {
		if err := os.MkdirAll(filepath.Join(local, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	nodes := []FolderNode{
		{Rel: "a", Checked: false},
		{Rel: "a/b", Checked: false},
		{Rel: "c", Checked: true},
		{Rel: "d", Checked: false},
		{Rel: "missing", Checked: false},
	}
	if got, want := unselectedLocal(local, nodes), []string{"a", "d"}; !slices.Equal(got, want) {
		t.Errorf("unselectedLocal = %v, want %v", got, want)
	}
}
