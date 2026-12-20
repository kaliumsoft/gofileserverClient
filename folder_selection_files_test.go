package main

import (
	"context"
	"net/http"
	"testing"
)

// The mapping root must list without a sub-path (regression: "invalid remote path \"\"").
func TestRootFilesListed(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(207)
		w.Write([]byte(`<multistatus xmlns="DAV:">
 <response><href>/remote.php/dav/files/test/test/</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response>
 <response><href>/remote.php/dav/files/test/test/notes.txt</href><propstat><prop><resourcetype/></prop></propstat></response>
 <response><href>/remote.php/dav/files/test/test/photos/</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response>
</multistatus>`))
	})}
	if err := addAccount(ctx, "https://files.example.org", "test", "secret"); err != nil {
		t.Fatal(err)
	}
	as, err := accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer deleteCredential(as[0].ID)
	if err := addMapping(ctx, as[0].ID, "test", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ms, err := mappings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := (Service{}).RemoteSubfolders(ms[0].ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 {
		t.Fatalf("unexpected nodes %+v", nodes)
	}
}
