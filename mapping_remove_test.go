package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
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
