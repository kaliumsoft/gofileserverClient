package client

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

func TestPendingResolutionsUntilTheSyncAppliesThem(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "theirs")
	r.write("a.txt", "mine")
	r.mustSync()
	// The trash holds the sync in the middle of applying the choice.
	inTrash, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer r.waitIdle()
	defer finish()
	trashItem = func(p string) error {
		close(inTrash)
		<-release
		return os.Remove(p)
	}
	r.check((Service{}).ResolveConflicts(r.m.ID, []string{"a.txt"}, resolveKeepRemote))
	<-inTrash
	want := map[string]string{"a.txt": resolveKeepRemote}
	got := (Service{}).PendingResolutions(r.m.ID)
	if !maps.Equal(got, want) {
		t.Fatalf("pending %v, want %v", got, want)
	}
	delete(got, "a.txt") // the caller has a copy
	if got := (Service{}).PendingResolutions(r.m.ID); !maps.Equal(got, want) {
		t.Fatalf("pending after changing the copy %v, want %v", got, want)
	}
	finish()
	r.waitIdle()
	if got := (Service{}).PendingResolutions(r.m.ID); got == nil || len(got) != 0 {
		t.Fatalf("pending after the sync %#v, want an empty map", got)
	}
	r.wantConflicts()
}

// A choice for a file that was deleted here after the server changed it.
func TestResolveWhenTheLocalFileIsGone(t *testing.T) {
	const reason = "a.txt: local file was deleted after the remote version changed; remote file preserved"
	for _, action := range []string{resolveKeepLocal, resolveKeepRemote, resolveKeepBoth} {
		for _, changedAgain := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s changed again %v", action, changedAgain), func(t *testing.T) {
				r := newRig(t)
				r.write("a.txt", "one")
				r.write("other.txt", "o")
				r.mustSync()
				r.check(os.Remove(r.path("a.txt")))
				r.dav.put("a.txt", "two")
				r.mustSync()
				r.wantConflicts(reason)
				server, local, requests := "two", "two", []string{"GET a.txt"}
				if action == resolveKeepLocal {
					server, local, requests = "<absent>", "<absent>", []string{"DELETE a.txt"}
				}
				if changedAgain {
					r.dav.put("a.txt", "three")
					server, local, requests = "three", "<absent>", nil
				}
				r.dav.onRequest(nil)
				r.check((Service{}).ResolveConflicts(r.m.ID, []string{"a.txt"}, action))
				r.waitIdle()
				check := func() {
					t.Helper()
					if got := r.dav.requests(); !slices.Equal(got, requests) {
						t.Fatalf("requests %q, want %q", got, requests)
					}
					if r.read("a.txt") != local || r.dav.read("a.txt") != server {
						t.Fatalf("local %q, server %q", r.read("a.txt"), r.dav.read("a.txt"))
					}
					if r.read("other.txt") != "o" || r.dav.read("other.txt") != "o" || len(r.trashed) != 0 {
						t.Fatalf("other %q %q, trashed %v", r.read("other.txt"), r.dav.read("other.txt"), r.trashed)
					}
					if changedAgain {
						r.wantConflicts(reason)
					} else {
						r.wantConflicts()
					}
				}
				check()
				r.mustSync() // changes nothing
				check()
			})
		}
	}
}
