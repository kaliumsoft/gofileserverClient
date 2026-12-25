package client

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestPauseStopsAWaitingJob(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.dav.put("sub/a.txt", "a")
	second := t.TempDir()
	r.check(addMapping(ctx, r.a.ID, "s/sub", second))
	ms, err := mappings(ctx)
	r.check(err)
	waiting := ms[1].ID
	release := make(chan struct{})
	var once sync.Once
	r.dav.onRequest(func(http.ResponseWriter, *http.Request, string) bool {
		once.Do(func() { <-release }) // holds the first folder, so the second one waits
		return false
	})
	_, err = desktop.enqueue(ctx, "")
	r.check(err)
	if got := (Service{}).Queue().Waiting; !slices.Equal(got, []string{waiting}) {
		t.Fatalf("waiting %v", got)
	}
	r.check((Service{}).SetPaused(waiting, true))
	queue := (Service{}).Queue()
	if len(queue.Waiting) != 0 || queue.Jobs[waiting].State != "paused" {
		t.Fatalf("queue %+v", queue)
	}
	close(release)
	r.waitIdle()
	results, err := desktop.enqueue(ctx, waiting)
	r.check(err)
	r.waitIdle()
	if _, err := os.Stat(filepath.Join(second, "a.txt")); err == nil || !slices.Equal(results, []SyncResult{{waiting, "Paused"}}) {
		t.Fatalf("the paused folder was synced: %+v", results)
	}
	if r.read("sub/a.txt") != "a" {
		t.Fatal("the other folder did not sync")
	}
}

// A run asked for after quit began must not outlive it.
func TestRunStartedAfterQuitIsCancelled(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "a")
	ctx, quit := context.WithCancel(context.Background())
	quit()
	setBase := func(base context.Context) {
		desktop.Lock()
		defer desktop.Unlock()
		desktop.base = base
	}
	setBase(ctx)
	defer setBase(nil)
	_, err := desktop.enqueue(context.Background(), r.m.ID)
	r.check(err)
	r.waitIdle()
	if got := (Service{}).Queue().Jobs[r.m.ID].State; got != "stopped" {
		t.Fatalf("state %q", got)
	}
	if _, err := os.Stat(filepath.Join(r.local, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("the cancelled run synced a file: %v", err)
	}
}

// Quit waits for cancelled runs, so that they remove their partial downloads.
func TestWaitAfterStopRemovesPartialDownload(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "a")
	started := make(chan struct{})
	r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method != "GET" {
			return false
		}
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("part"))
		w.(http.Flusher).Flush()
		close(started)
		<-q.Context().Done() // until the client gives up
		return true
	})
	_, err := desktop.enqueue(context.Background(), r.m.ID)
	r.check(err)
	<-started
	partial := func() []string {
		names, err := filepath.Glob(filepath.Join(r.local, tempPrefix+"*"))
		r.check(err)
		return names
	}
	if len(partial()) != 1 {
		t.Fatalf("partial downloads %q, want one", partial())
	}
	stopRunning("")
	if left := desktop.wait(quitWait); left != 0 || len(partial()) != 0 {
		t.Fatalf("%d runs left, partial downloads %q", left, partial())
	}
}

func TestWaitGivesUpOnARunThatNeverEnds(t *testing.T) {
	q := syncQueue{running: map[string]*syncJob{"stuck": {done: make(chan struct{})}}}
	start := time.Now()
	if left := q.wait(50 * time.Millisecond); left != 1 || time.Since(start) > quitWait {
		t.Fatalf("%d runs left after %v", left, time.Since(start))
	}
}

func TestMoveSync(t *testing.T) {
	order := func() (ids string) {
		for _, id := range (Service{}).Queue().Waiting {
			ids += id
		}
		return ids
	}
	set := func(jobs []*syncJob) {
		desktop.Lock()
		defer desktop.Unlock()
		desktop.waiting = jobs
	}
	set([]*syncJob{{mapping: Mapping{ID: "a"}}, {mapping: Mapping{ID: "b"}}, {mapping: Mapping{ID: "c"}}})
	defer set(nil)
	for _, step := range []struct {
		id    string
		delta int
		ok    bool
		want  string
	}{
		{"b", -1, true, "bac"},
		{"b", -1, false, "bac"}, // past the start
		{"a", 1, true, "bca"},
		{"a", 1, false, "bca"}, // past the end
		{"b", 2, false, "bca"},
		{"x", 1, false, "bca"},
	} {
		if err := (Service{}).MoveSync(step.id, step.delta); (err == nil) != step.ok || order() != step.want {
			t.Fatalf("move %s %d: %v, order %s", step.id, step.delta, err, order())
		}
	}
}

// Only the file watcher asks for quick runs. A request for a complete run wins over them.
func TestCompleteRunWinsOverQuick(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id := r.m.ID
	quick := func() {
		_, err := desktop.enqueueChoice(ctx, id, "", true)
		r.check(err)
	}
	complete := func() {
		_, err := desktop.enqueue(ctx, id)
		r.check(err)
	}
	// A job of another folder on the same server holds this one in the queue.
	u, err := url.Parse(r.a.Server)
	r.check(err)
	reset := func() {
		desktop.Lock()
		defer desktop.Unlock()
		delete(desktop.running, "other")
		delete(desktop.running, id)
		desktop.waiting = nil
	}
	defer reset()
	desktop.Lock()
	desktop.running["other"] = &syncJob{server: u.Host}
	desktop.Unlock()
	for _, step := range []struct {
		request func()
		want    bool
	}{{quick, true}, {quick, true}, {complete, false}, {quick, false}} {
		step.request()
		if desktop.waiting[0].quick != step.want {
			t.Fatalf("waiting job: quick %v, want %v", !step.want, step.want)
		}
	}
	job := &syncJob{server: u.Host}
	desktop.Lock()
	desktop.waiting = nil
	desktop.running[id] = job
	desktop.Unlock()
	for _, step := range []struct {
		request func()
		want    bool
	}{{quick, true}, {quick, true}, {complete, false}, {quick, false}} {
		step.request()
		if !job.again || job.againQuick != step.want {
			t.Fatalf("running job: again quick %v, want %v", !step.want, step.want)
		}
	}
	reset()

	// The run after a running job is quick: it does not list the unchanged folder again.
	r.dav.put("d/a", "a")
	release := make(chan struct{})
	var once sync.Once
	r.dav.onRequest(func(http.ResponseWriter, *http.Request, string) bool {
		once.Do(func() { <-release })
		return false
	})
	complete()
	quick()
	close(release)
	r.waitIdle()
	if got := r.dav.requests("PROPFIND d"); len(got) != 1 {
		t.Fatalf("listed %q, want d once", got)
	}
}
