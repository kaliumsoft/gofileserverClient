package client

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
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

// The watcher reads the whole folder before it is ready, which takes minutes for a big one. Syncs must not wait for it.
func TestSyncDoesNotWaitForTheWatcher(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "a")
	r.dav.put("sub/c.txt", "c")
	r.sync()
	ready := make(chan struct{})
	old := watchFiles
	watchFiles = func(ctx context.Context, path string, options mygo.FileWatchOptions) (*mygo.FileWatcher, error) {
		options.Ignore("a.txt", false)
		<-ready
		return old(ctx, path, options)
	}
	// Watchers run only with a background context.
	ctx, cancel := context.WithCancel(context.Background())
	background := func(ctx context.Context) {
		desktop.background.Lock()
		desktop.background.ctx = ctx
		desktop.background.Unlock()
	}
	background(ctx)
	started := make(chan struct{})
	r.Cleanup(func() {
		cancel()
		stopWatch(r.m.ID)
		<-started
		r.waitIdle()
		background(nil)
		watchFiles = old
	})
	go func() { defer close(started); reconcileAll(ctx) }()
	until := func(what string, ok func() bool) {
		t.Helper()
		for range 500 {
			if ok() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("%s: %+v", what, (Service{}).Queue().Jobs[r.m.ID])
	}
	until("no sync before the watcher was ready", func() bool { return (Service{}).Queue().Jobs[r.m.ID].State == "done" })
	if text := (Service{}).Queue().Watchers[r.m.ID]; !strings.HasSuffix(text, "· 1 of about 3 files and folders") {
		t.Errorf("watcher progress %q", text)
	}
	// Changed after the sync looked and before the watcher did: the watcher reports no event for it.
	r.write("b.txt", "b")
	close(ready)
	until("the change before the watcher was ready is lost", func() bool { return r.dav.read("b.txt") == "b" })
	if text := (Service{}).Queue().Watchers[r.m.ID]; text != "" {
		t.Errorf("a ready watcher still shows %q", text)
	}
}

// Pause also ends a watcher that still reads the folder, and resume starts a new one.
func TestPauseStopsTheWatcher(t *testing.T) {
	r := newRig(t)
	old := watchFiles
	reading, ended := make(chan struct{}, 9), make(chan bool, 9)
	watchFiles = func(ctx context.Context, _ string, options mygo.FileWatchOptions) (*mygo.FileWatcher, error) {
		reading <- struct{}{}
		<-ctx.Done()
		ended <- options.Ignore("rest", true) // what is left is skipped
		return nil, ctx.Err()
	}
	// Watchers run only with a background context.
	ctx, cancel := context.WithCancel(context.Background())
	background := func(ctx context.Context) {
		desktop.background.Lock()
		desktop.background.ctx = ctx
		desktop.background.Unlock()
	}
	background(ctx)
	r.Cleanup(func() {
		cancel()
		<-ended
		r.waitIdle()
		background(nil)
		watchFiles = old
	})
	wait := func(what string, c <-chan bool) {
		t.Helper()
		select {
		case skipped := <-c:
			if !skipped {
				t.Fatal("it reads the rest of the folder")
			}
		case <-time.After(5 * time.Second):
			ended <- true // for the cleanup
			t.Fatal(what)
		}
	}
	watchMappingByID(r.m.ID)
	<-reading
	r.check((Service{}).SetPaused(r.m.ID, true))
	wait("pause did not stop the watcher", ended)
	if text := (Service{}).Queue().Watchers[r.m.ID]; text != "" {
		t.Fatalf("still shows %q", text)
	}
	r.check((Service{}).SetPaused(r.m.ID, false))
	<-reading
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
