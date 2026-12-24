package client

import (
	"context"
	"testing"
)

func TestSyncServerFolderWithColon(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	// The first part of a URL is special with a colon: check it right below the account root too.
	got, err := remoteFolderURL(Account{Server: "https://h", Username: "u"}, "a:b")
	if err != nil || got != "https://h/remote.php/dav/files/u/a:b" {
		t.Fatal(got, err)
	}
	// The fake server has only the folder "s" below the account root.
	const folder = "s/Trip: Rome"
	r.dav.put("Trip: Rome/x.txt", "x")
	r.dav.put("Trip: Rome/a:b/c: d.txt", "d")
	r.check((Service{}).RemoveMapping(r.m.ID, false))
	alias := "Home"
	r.check(saveAccount(ctx, r.a.ID, r.a.Server, r.a.Username, "", &alias))
	if names, err := (Service{}).RemoteFolders(r.a.ID, folder); err != nil || len(names) != 1 || names[0] != "a:b" {
		t.Fatal(names, err)
	}
	r.check(addMapping(ctx, r.a.ID, folder, r.local))
	ms, err := mappings(ctx)
	r.check(err)
	r.m = ms[0]
	if r.m.RemoteLabel != "Home:"+folder {
		t.Fatal(r.m.RemoteLabel)
	}
	r.write("y.txt", "y")
	r.write("e:f/g.txt", "g") // a colon in the first part of a path inside the sync folder
	r.mustSync()
	if x, d := r.read("x.txt"), r.read("a:b/c: d.txt"); x != "x" || d != "d" {
		t.Fatal(x, d)
	}
	if y, g := r.dav.read("Trip: Rome/y.txt"), r.dav.read("Trip: Rome/e:f/g.txt"); y != "y" || g != "g" {
		t.Fatal(y, g)
	}
}
