package client

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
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

// The watcher lists every folder before it is ready, which takes a while for a big one. Syncs must not wait for it.
func TestSyncDoesNotWaitForTheWatcher(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "a")
	r.dav.put("sub/c.txt", "c")
	r.dav.put("sub2/d.txt", "d")
	r.sync()
	ready := make(chan struct{})
	old := watchFiles
	watchFiles = func(ctx context.Context, path string, options mygo.FileWatchOptions) (*mygo.FileWatcher, error) {
		options.Ignore("a.txt", false) // a file, as when it polls: not counted
		options.Ignore("sub", true)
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
	if text := (Service{}).Queue().Watchers[r.m.ID]; !strings.HasSuffix(text, "· 1 of about 2 folders") {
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

// A file saved while a sync runs looks like the sync's own writing. It must still be uploaded, without another change.
func TestChangeDuringSyncIsNotLost(t *testing.T) {
	r := newRig(t)
	old := localRetryDelay
	localRetryDelay = 100 * time.Millisecond
	t.Cleanup(func() { localRetryDelay = old })
	r.write("a.txt", "a")
	var once sync.Once
	r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method == "PUT" { // the sync has looked at the local folder by now
			once.Do(func() {
				if err := os.WriteFile(r.path("b.txt"), []byte("b"), 0644); err != nil {
					t.Error(err)
				}
				time.Sleep(1500 * time.Millisecond) // longer than the watcher collects changes
			})
		}
		return false
	})
	r.watch() // its first sync makes the upload
	for range 500 {
		if r.dav.read("b.txt") == "b" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the change during the sync is lost")
}

// Every run of a failing download writes and removes a temporary file. The runs that this starts must get rarer.
func TestOwnWritesDoNotLoop(t *testing.T) {
	r := newRig(t)
	oldDelay, oldWatch := localRetryDelay, watchFiles
	localRetryDelay = 200 * time.Millisecond
	watchFiles = func(ctx context.Context, path string, options mygo.FileWatchOptions) (*mygo.FileWatcher, error) {
		options.Debounce = 50 * time.Millisecond // so the delay sets the pace
		return oldWatch(ctx, path, options)
	}
	t.Cleanup(func() { localRetryDelay, watchFiles = oldDelay, oldWatch })
	r.dav.put("a.txt", "a")
	r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method != "GET" {
			return false
		}
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("part"))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	r.watch()
	// The first sync, then the ones after 0.2, 0.4, 0.8 and 1.6 seconds. Without growing delays there are over 10.
	time.Sleep(3 * time.Second)
	if n := len(r.dav.requests("GET")); n < 3 || n > 6 {
		t.Fatalf("%d downloads in 3 seconds, want 3 to 6", n)
	}
}

// A delayed sync shows in Queue() until a run starts or the folder is paused. It waits longer after a run that did
// nothing, and the first delay again after one that uploaded.
func TestPlannedSync(t *testing.T) {
	r := newRig(t)
	old := localRetryDelay
	localRetryDelay = time.Minute // never due during the test
	t.Cleanup(func() { localRetryDelay = old })
	until := func(what string, ok func() bool) {
		t.Helper()
		for range 500 {
			if ok() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal(what)
	}
	r.watch()
	until("no first sync", func() bool { return (Service{}).Queue().Jobs[r.m.ID].State == "done" })
	// delay waits for the plan and returns how far off it is.
	delay := func() time.Duration {
		t.Helper()
		until("no sync planned", func() bool {
			q := (Service{}).Queue()
			return q.Planned[r.m.ID] && strings.HasPrefix(q.Watchers[r.m.ID], "Changes seen during the last sync. Checking again at ")
		})
		desktop.background.Lock()
		defer desktop.background.Unlock()
		return time.Until(time.Unix(0, desktop.background.watching[r.m.ID].planned.Load()))
	}
	// touch changes the folder as the sync's own temporary files do.
	touch := func() {
		r.write(tempPrefix+"x", "")
		r.check(os.Remove(r.path(tempPrefix + "x")))
	}
	syncNow := func() {
		t.Helper()
		_, err := desktop.enqueue(context.Background(), r.m.ID)
		r.check(err)
		if q := (Service{}).Queue(); q.Planned[r.m.ID] || q.Watchers[r.m.ID] != "" {
			t.Fatalf("still planned after a sync started: %q", q.Watchers[r.m.ID])
		}
		r.waitIdle()
	}
	touch()
	if d := delay(); d > time.Minute {
		t.Fatalf("first delay %s", d)
	}
	syncNow() // does nothing
	touch()
	if d := delay(); d <= time.Minute {
		t.Fatalf("delay %s after a sync that did nothing, want 2 minutes", d)
	}
	r.write("up.txt", "u")
	syncNow() // uploads; the change is reported after it has started
	if d := delay(); d > time.Minute {
		t.Fatalf("delay %s after an upload, want 1 minute", d)
	}
	if r.dav.read("up.txt") != "u" {
		t.Fatal("not uploaded")
	}
	r.check((Service{}).SetPaused(r.m.ID, true))
	if q := (Service{}).Queue(); q.Planned[r.m.ID] || q.Watchers[r.m.ID] != "" {
		t.Fatalf("still planned after pause: %q", q.Watchers[r.m.ID])
	}
}

// What makes the next delayed sync come soon: transfers and deletions on either side.
func TestRunReportsChanges(t *testing.T) {
	r := newRig(t)
	run := func(what string, want bool, deleted int) {
		t.Helper()
		changed := false
		msg, err := syncMappingWithOptions(context.Background(), r.m, r.a, syncOptions{changed: &changed})
		r.check(err)
		if changed != want {
			t.Fatalf("%s: changed = %v", what, changed)
		}
		if !strings.Contains(msg, fmt.Sprintf(", %d deleted,", deleted)) {
			t.Fatalf("%s: message = %q", what, msg)
		}
	}
	for _, name := range []string{"a", "b", "keep"} {
		r.dav.put(name, name)
	}
	run("download", true, 0)
	run("nothing", false, 0)
	r.write("up.txt", "u")
	run("upload", true, 0)
	r.check(os.Remove(r.path("a")))
	run("delete on the server", true, 1)
	r.dav.rm("b")
	run("delete here", true, 1)
	run("nothing again", false, 0)
}
