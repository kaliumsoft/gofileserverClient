package client

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Quit cancels the runs, drops the waiting ones and waits, also for a run that applies a conflict choice.
func TestQuitWaitsForAResolveRun(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "theirs")
	r.write("a.txt", "mine")
	r.mustSync()
	r.wantConflicts("a.txt: local file already exists")

	ctx, cancel := context.WithCancel(context.Background())
	setBase := func(base context.Context) {
		desktop.Lock()
		defer desktop.Unlock()
		desktop.base = base
	}
	setBase(ctx)
	inTrash, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer func() {
		finish()
		cancel()
		r.waitIdle()
		setBase(nil)
		desktop.Lock()
		delete(desktop.status, "queued")
		desktop.Unlock()
	}()
	trashItem = func(p string) error {
		close(inTrash)
		<-release
		return os.Remove(p)
	}
	r.check((Service{}).ResolveConflicts(r.m.ID, []string{"a.txt"}, resolveKeepRemote))
	<-inTrash
	desktop.Lock() // a second folder on the same server waits for its turn
	desktop.waiting = append(desktop.waiting, &syncJob{mapping: Mapping{ID: "queued"}, server: desktop.running[r.m.ID].server})
	desktop.Unlock()

	returned := make(chan struct{})
	go func() {
		quitSync(cancel)
		close(returned)
	}()
	select {
	case <-returned:
		t.Fatal("quit did not wait for the run")
	case <-time.After(100 * time.Millisecond):
	}
	if ctx.Err() == nil {
		t.Fatal("quit did not cancel")
	}
	finish()
	select {
	case <-returned:
	case <-time.After(quitWait / 2):
		t.Fatal("quit did not return after the run ended")
	}
	desktop.Lock()
	running, waiting := len(desktop.running), len(desktop.waiting)
	desktop.Unlock()
	partial, err := filepath.Glob(filepath.Join(r.local, tempPrefix+"*"))
	r.check(err)
	if running != 0 || waiting != 0 || len(partial) != 0 {
		t.Fatalf("%d runs and %d waiting left, temporary files %q", running, waiting, partial)
	}
}
