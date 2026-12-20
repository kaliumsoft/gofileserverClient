package main

import (
	"context"
	"net/http"
	"testing"
)

// A running sync holds its server's read lock. Adding an account and a folder must still work.
func TestAddWhileSyncRunning(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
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
