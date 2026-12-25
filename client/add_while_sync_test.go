package client

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A running sync holds its server's read lock. Adding an account and a folder must still work.
func TestAddWhileSyncRunning(t *testing.T) {
	isolateConfig(t)
	ctx := context.Background()
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(207)
		w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>/remote.php/dav/files/test/</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response></multistatus>`))
	})}
	serverLock("https://files.example.org").RLock()
	defer serverLock("https://files.example.org").RUnlock()
	if err := addAccount(ctx, "https://files.example.org", "test", "secret"); err != nil {
		t.Fatalf("add account during sync: %v", err)
	}
	as, err := accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer deleteCredential(as[0].ID)
	if err := addMapping(ctx, as[0].ID, "", t.TempDir()); err != nil {
		t.Fatalf("add folder during sync: %v", err)
	}
}

// An added folder starts to sync by itself. The other folders are not queued with it.
func TestAddMappingStartsSync(t *testing.T) {
	r := newRig(t) // holds one folder that never synced
	r.dav.put("sub/a.txt", "a")
	// Watchers and syncs run only with a background context.
	ctx, cancel := context.WithCancel(context.Background())
	desktop.background.Lock()
	desktop.background.ctx = ctx
	desktop.background.Unlock()
	var added string
	defer func() {
		cancel()
		r.waitIdle()
		stopWatch(added)
		desktop.background.Lock()
		desktop.background.ctx = nil
		desktop.background.Unlock()
	}()

	local := t.TempDir()
	r.check((Service{}).AddMapping(r.a.ID, "s/sub", local))
	ms, err := mappings(ctx)
	r.check(err)
	for _, m := range ms {
		if m.ID != r.m.ID {
			added = m.ID
		}
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if data, _ := os.ReadFile(filepath.Join(local, "a.txt")); string(data) == "a" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not synced: %+v", (Service{}).Queue().Jobs[added])
		}
	}
	desktop.background.Lock()
	watched := desktop.background.watching[added].cancel != nil
	other := desktop.background.watching[r.m.ID].cancel != nil
	desktop.background.Unlock()
	if !watched || other {
		t.Fatalf("watched: new folder %v, other folder %v", watched, other)
	}
	if status, queued := (Service{}).Queue().Jobs[r.m.ID]; queued {
		t.Fatalf("the other folder was queued: %+v", status)
	}
}
