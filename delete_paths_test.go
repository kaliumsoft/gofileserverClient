package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

const testRootResponse = `<response><href>/remote.php/dav/files/test/test/</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response>`

// setupDeleteTest creates an account, a mapping on a temp local folder and a mock server.
// entries are extra PROPFIND responses (files in the root). deleted collects DELETE paths.
func setupDeleteTest(t *testing.T, entries string, deleted *[]string) (Mapping, Account, string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	old := davClient
	t.Cleanup(func() { davClient = old })
	listing := `<multistatus xmlns="DAV:">` + testRootResponse + entries + `</multistatus>`
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(207)
			w.Write([]byte(listing))
		case "DELETE":
			*deleted = append(*deleted, r.URL.Path)
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(500)
		}
	})}
	if err := addAccount(ctx, "https://files.example.org", "test", "secret"); err != nil {
		t.Fatal(err)
	}
	as, err := accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deleteCredential(as[0].ID) })
	local := t.TempDir()
	if err := addMapping(ctx, as[0].ID, "test", local); err != nil {
		t.Fatal(err)
	}
	ms, err := mappings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return ms[0], as[0], local
}

func fileEntry(name, etag string) string {
	return `<response><href>` + name + `</href><propstat><prop><resourcetype/><getetag>"` + etag + `"</getetag></prop></propstat></response>`
}

// Remote file gone, local copy unchanged since last sync: the local copy goes to the trash.
func TestRemoteDeletedLocalUnchangedIsTrashed(t *testing.T) {
	ctx := context.Background()
	var deleted []string
	m, a, local := setupDeleteTest(t, "", &deleted)
	file := filepath.Join(local, "gone.txt")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := openMappingDB(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	h, err := fileHash(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveBaseline(ctx, db, m.ID, "gone.txt", `"one"`, h); err != nil {
		t.Fatal(err)
	}
	db.Close()

	var trashed []string
	old := trashItem
	defer func() { trashItem = old }()
	trashItem = func(p string) error { trashed = append(trashed, p); return os.Remove(p) }

	if _, err := syncMappingWithOptions(ctx, m, a, syncOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(trashed) != 1 || trashed[0] != file {
		t.Fatalf("want %s trashed, got %v", file, trashed)
	}
	if len(deleted) != 0 {
		t.Fatalf("remote DELETE sent for a remotely deleted file: %v", deleted)
	}
}

// Remote file gone and local copy changed: the local copy is kept and a conflict is recorded.
func TestRemoteDeletedLocalChangedIsKept(t *testing.T) {
	ctx := context.Background()
	var deleted []string
	m, a, local := setupDeleteTest(t, "", &deleted)
	file := filepath.Join(local, "gone.txt")
	if err := os.WriteFile(file, []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := openMappingDB(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveBaseline(ctx, db, m.ID, "gone.txt", `"one"`, "0000"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	var trashed []string
	old := trashItem
	defer func() { trashItem = old }()
	trashItem = func(p string) error { trashed = append(trashed, p); return os.Remove(p) }

	if _, err := syncMappingWithOptions(ctx, m, a, syncOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(trashed) != 0 {
		t.Fatalf("changed local file was trashed: %v", trashed)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("local file gone: %v", err)
	}
	cs, err := conflicts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 {
		t.Fatalf("want 1 conflict, got %d", len(cs))
	}
}

// Local copy deleted, server copy unchanged since last sync: only that server copy is deleted.
// A second synced file stays on disk so the missing-folder safety check does not trigger.
func TestLocalDeletedRemoteUnchangedDeletesRemote(t *testing.T) {
	ctx := context.Background()
	var deleted []string
	entries := fileEntry("server.txt", "one") + fileEntry("keep.txt", "two")
	m, a, local := setupDeleteTest(t, entries, &deleted)
	keep := filepath.Join(local, "keep.txt")
	if err := os.WriteFile(keep, []byte("k"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := openMappingDB(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	h, err := fileHash(ctx, keep)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveBaseline(ctx, db, m.ID, "keep.txt", `"two"`, h); err != nil {
		t.Fatal(err)
	}
	if err := saveBaseline(ctx, db, m.ID, "server.txt", `"one"`, "0000"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	if _, err := syncMappingWithOptions(ctx, m, a, syncOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || filepath.Base(deleted[0]) != "server.txt" {
		t.Fatalf("want only server.txt deleted on server, got %v", deleted)
	}
}
