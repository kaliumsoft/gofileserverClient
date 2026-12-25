package client

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
)

// watch starts the folder watcher as the desktop app does.
func (r *rig) watch() {
	ctx, cancel := context.WithCancel(context.Background())
	startMappingWatch(ctx, r.m)
	r.Cleanup(func() {
		cancel()
		stopWatch(r.m.ID)
		r.waitIdle()
	})
}

// The watcher's default limit is 8192 files and folders.
func TestBigFolderIsWatched(t *testing.T) {
	r := newRig(t)
	r.check((Service{}).SaveExclusions(r.m.ID, "/many")) // watched, but not worth uploading here
	r.check(os.Mkdir(r.path("many"), 0755))
	for i := range 8300 {
		r.check(os.WriteFile(r.path(fmt.Sprintf("many/%d", i)), nil, 0644))
	}
	r.watch()
	r.write("edit.txt", "e")
	for range 1000 {
		if r.dav.read("edit.txt") == "e" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the edit did not start a sync")
}

// A download that breaks off removes its temporary file. That must not count as a change, or the next try comes at once.
func TestBrokenDownloadWaitsForItsRetry(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "a")
	r.watch()
	r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method != "GET" {
			return false
		}
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("part"))
		w.(http.Flusher).Flush()
		time.Sleep(time.Second) // longer than the watcher collects changes
		panic(http.ErrAbortHandler)
	})
	_, err := desktop.enqueue(context.Background(), r.m.ID)
	r.check(err)
	time.Sleep(2500 * time.Millisecond)
	r.waitIdle()
	if n := len(r.dav.requests("GET")); n != 1 {
		t.Fatalf("%d downloads, want 1", n)
	}
}
