package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConflictCopyPathAvoidsExisting(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "a.jpg")
	if err := os.WriteFile(first, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	got := conflictCopyPath(first)
	if got != filepath.Join(dir, "a (local copy).jpg") {
		t.Fatal(got)
	}
	if err := os.WriteFile(got, []byte("y"), 0600); err != nil {
		t.Fatal(err)
	}
	if next := conflictCopyPath(first); next != filepath.Join(dir, "a (local copy 2).jpg") {
		t.Fatal(next)
	}
}
