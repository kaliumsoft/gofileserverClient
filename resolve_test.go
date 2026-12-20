package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConflictCopyPathReservesUniqueNames(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "a.jpg")
	if err := os.WriteFile(first, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := conflictCopyPath(first)
	if err != nil || got != filepath.Join(dir, "a (local copy).jpg") {
		t.Fatal(got, err)
	}
	// The name is reserved on disk, so a second call cannot pick it again.
	next, err := conflictCopyPath(first)
	if err != nil || next != filepath.Join(dir, "a (local copy 2).jpg") {
		t.Fatal(next, err)
	}
}

func TestConflictCopyPathFailsOnLongName(t *testing.T) {
	dir := t.TempDir()
	long := filepath.Join(dir, strings.Repeat("a", 250)+".txt")
	if _, err := conflictCopyPath(long); err == nil {
		t.Fatal("want an error instead of retrying forever")
	}
}
