package client

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestOverlapsAny(t *testing.T) {
	remaining := []string{filepath.FromSlash("/data/photos"), filepath.FromSlash("/data/docs/work")}
	cases := map[string]bool{
		"/data/photos":      true,  // same folder
		"/data":             true,  // contains a remaining folder
		"/data/photos/2024": true,  // inside a remaining folder
		"/data/docs":        true,  // contains a remaining folder
		"/data/photos-old":  false, // prefix only, not a path parent
		"/data/music":       false,
		"D:/data/photos":    false, // another drive
	}
	for folder, want := range cases {
		if got := overlapsAny(filepath.FromSlash(folder), remaining); got != want {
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

// Unticked folders go to the trash when asked, but not with a ticked folder inside. Ticking them again brings them back.
func TestTrashExcludedFolders(t *testing.T) {
	r := newRig(t)
	for _, rel := range []string{"docs/a.txt", "photos/2023/b.raw", "photos/2024/c.raw"} {
		r.dav.put(rel, rel)
	}
	r.mustSync()
	trashed := make(chan string, 5)
	trashItem = func(p string) error {
		err := os.RemoveAll(p)
		trashed <- filepath.Base(p)
		return err
	}
	nodes := []FolderNode{{Rel: "docs"}, {Rel: "photos"}, {Rel: "photos/2023"}, {Rel: "photos/2024", Checked: true}}
	offered, err := (Service{}).SaveFolderSelection(r.m.ID, nodes)
	r.check(err)
	if want := []string{"docs"}; !slices.Equal(offered, want) {
		t.Fatalf("offered %v, want %v", offered, want)
	}
	r.check((Service{}).TrashExcludedFolders(r.m.ID, []string{"docs", "photos", "photos/2024"}))
	if got := <-trashed; got != "docs" {
		t.Fatalf("trashed %s", got)
	}
	r.mustSync()
	if got, want := r.tree(), "photos/ photos/2023/ photos/2023/b.raw photos/2024/ photos/2024/c.raw"; got != want {
		t.Fatalf("local %q, want %q", got, want)
	}
	for i := range nodes {
		nodes[i].Checked = true
	}
	_, err = (Service{}).SaveFolderSelection(r.m.ID, nodes)
	r.check(err)
	r.mustSync()
	r.wantTree("docs/ docs/a.txt photos/ photos/2023/ photos/2023/b.raw photos/2024/ photos/2024/c.raw")
	if len(trashed) != 0 {
		t.Fatalf("also trashed %s", <-trashed)
	}
}

func TestRemoveMappingTrashesOnlyTheLocalFolder(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "a")
	r.mustSync()
	trashed := make(chan string, 1)
	trashItem = func(p string) error { trashed <- p; return nil }
	r.check((Service{}).RemoveMapping(r.m.ID, true))
	if got := <-trashed; got != r.local {
		t.Fatalf("trashed %s, want %s", got, r.local)
	}
	if ms, err := mappings(context.Background()); err != nil || len(ms) != 0 {
		t.Fatalf("folders left: %v, %v", ms, err)
	}
	if r.dav.tree() != "a.txt" {
		t.Fatalf("server has %q", r.dav.tree())
	}
}

func TestRemoveMappingDuringASync(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "a")
	started := make(chan struct{})
	var once sync.Once
	r.dav.onRequest(func(_ http.ResponseWriter, req *http.Request, _ string) bool {
		if req.Method == "GET" {
			once.Do(func() { close(started) })
			time.Sleep(200 * time.Millisecond)
		}
		return false
	})
	// Watchers run only with a background context.
	ctx, cancel := context.WithCancel(context.Background())
	desktop.background.Lock()
	desktop.background.ctx = ctx
	desktop.background.Unlock()
	defer func() {
		cancel()
		desktop.background.Lock()
		desktop.background.ctx = nil
		desktop.background.Unlock()
	}()
	watching := func() bool {
		desktop.background.Lock()
		defer desktop.background.Unlock()
		return desktop.background.watching[r.m.ID].cancel != nil
	}
	watchMappingByID(r.m.ID)
	if !watching() {
		t.Fatal("no watcher")
	}
	_, err := desktop.enqueue(ctx, r.m.ID)
	r.check(err)
	<-started
	scheduleRetry(r.m.ID)
	r.check((Service{}).RemoveMapping(r.m.ID, false))
	startMappingWatch(ctx, r.m) // as a run does that read the folder before it was removed
	desktop.backoff.Lock()
	retry := desktop.backoff.timers[r.m.ID] != nil
	desktop.backoff.Unlock()
	if watching() || retry {
		t.Fatalf("watcher %v, retry %v", watching(), retry)
	}
	ms, err := mappings(ctx)
	r.check(err)
	if status, ok := (Service{}).Queue().Jobs[r.m.ID]; ok || len(ms) != 0 {
		t.Fatalf("status %+v, folders %v", status, ms)
	}
}

func TestRemoveMappingOfABusyFolder(t *testing.T) {
	r := newRig(t)
	old := removeLockWait
	defer func() { removeLockWait = old }()
	removeLockWait = 100 * time.Millisecond
	fails := func(want error) {
		t.Helper()
		start := time.Now()
		if err := (Service{}).RemoveMapping(r.m.ID, false); !errors.Is(err, want) || time.Since(start) < removeLockWait {
			t.Fatalf("after %s: %v", time.Since(start), err)
		}
	}
	mu := mappingLock(r.m.ID)
	mu.Lock()
	fails(errSyncRunning)
	mu.Unlock()
	unlock, err := lockMappingFile(r.m.ID)
	r.check(err)
	fails(errMappingBusy)
	unlock()
	// A failed removal leaves a folder that syncs as before.
	r.dav.put("a.txt", "a")
	if status, _ := queueRun(t, r.m.ID); status.State != "done" || r.read("a.txt") != "a" {
		t.Fatalf("status %+v", status)
	}
}

func TestRemoveAccountTrashesOnlyItsFolders(t *testing.T) {
	for _, trashLocal := range []bool{true, false} {
		r := newRig(t)
		ctx := context.Background()
		r.check(addAccount(ctx, r.a.Server, "other", "secret"))
		as, err := accounts(ctx)
		r.check(err)
		other := as[slices.IndexFunc(as, func(a Account) bool { return a.Username == "other" })]
		defer deleteCredential(other.ID)
		// The folder that has to stay comes first, so trashing it by mistake shows up.
		r.check(removeAccount(ctx, r.a.ID))
		r.check(addAccount(ctx, r.a.Server, "test", "secret"))
		as, err = accounts(ctx)
		r.check(err)
		mine := as[slices.IndexFunc(as, func(a Account) bool { return a.Username == "test" })]
		defer deleteCredential(mine.ID)
		kept, first, second := t.TempDir(), t.TempDir(), t.TempDir()
		r.check(addMapping(ctx, other.ID, "s", kept))
		r.check(addMapping(ctx, mine.ID, "s", first))
		r.check(addMapping(ctx, mine.ID, "s/sub", second))
		for _, dir := range []string{kept, first, second} {
			r.check(os.WriteFile(filepath.Join(dir, "f.txt"), []byte("f"), 0644))
		}
		trashed := make(chan string, 5)
		trashItem = func(p string) error {
			err := os.RemoveAll(p)
			trashed <- filepath.Base(p)
			return err
		}
		old := davClient
		defer func() { davClient = old }()
		davClient = &http.Client{Transport: mockDAV(func(_ http.ResponseWriter, req *http.Request) {
			t.Errorf("sent to the server: %s %s", req.Method, req.URL.Path)
		})}

		r.check((Service{}).RemoveAccount(mine.ID, trashLocal))
		if trashLocal {
			got := []string{<-trashed, <-trashed}
			want := []string{filepath.Base(first), filepath.Base(second)}
			if !slices.Equal(got, want) {
				t.Fatalf("trashed %v, want %v", got, want)
			}
		}
		time.Sleep(100 * time.Millisecond) // the trash runs in the background
		if len(trashed) != 0 {
			t.Fatalf("trashLocal %v: also trashed %s", trashLocal, <-trashed)
		}
		for dir, stays := range map[string]bool{kept: true, first: !trashLocal, second: !trashLocal} {
			if _, err := os.Stat(filepath.Join(dir, "f.txt")); (err == nil) != stays {
				t.Fatalf("trashLocal %v: %s: %v", trashLocal, dir, err)
			}
		}
		ms, err := mappings(ctx)
		r.check(err)
		as, err = accounts(ctx)
		r.check(err)
		if len(ms) != 1 || ms[0].Local != kept || len(as) != 1 || as[0].ID != other.ID {
			t.Fatalf("left: %+v %+v", ms, as)
		}
		davClient = old
	}
}
