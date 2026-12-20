package main

import (
	"context"
	"net/http"
	"testing"
)

// A folder the user stops must come back paused, so it does not resume on the next start.
func TestStopPersistsPause(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(207)
		w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>/</href></response></multistatus>`))
	})}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(addAccount(ctx, "https://files.example.org", "test", "secret"))
	as, err := accounts(ctx)
	must(err)
	defer deleteCredential(as[0].ID)
	must(addMapping(ctx, as[0].ID, "test", t.TempDir()))
	ms, err := mappings(ctx)
	must(err)
	id := ms[0].ID

	canceled := false
	desktop.Lock()
	desktop.running[id] = &syncJob{mapping: ms[0], cancel: func() { canceled = true }}
	desktop.Unlock()
	defer func() {
		desktop.Lock()
		delete(desktop.running, id)
		desktop.Unlock()
	}()

	(Service{}).StopSync(id)
	if !canceled {
		t.Fatal("run not canceled")
	}
	ms, err = mappings(ctx)
	must(err)
	if !ms[0].Paused {
		t.Fatal("stopped folder not saved as paused")
	}
}
