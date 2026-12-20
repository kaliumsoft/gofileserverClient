package main

import (
	"context"
	"net/http"
	"testing"
)

// Removing a paused folder must fail only while that folder or its server is busy.
func TestRemoveMappingBusyScope(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(207)
		w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>/remote.php/dav/files/test/</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response></multistatus>`))
	})}
	if err := addAccount(ctx, "https://files.example.org", "test", "secret"); err != nil {
		t.Fatal(err)
	}
	as, err := accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer deleteCredential(as[0].ID)
	if err := addMapping(ctx, as[0].ID, "", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ms, err := mappings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := ms[0].ID
	if err := setPaused(ctx, id, true); err != nil {
		t.Fatal(err)
	}

	// Another server's sync must not block removal.
	serverLock("https://other.example.org").RLock()
	if err := (Service{}).RemoveMapping(id, false); err != nil {
		t.Fatalf("remove paused folder while other server syncs: %v", err)
	}
	serverLock("https://other.example.org").RUnlock()
}
