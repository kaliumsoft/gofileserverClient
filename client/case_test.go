package client

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// oneFile reports whether the test disk takes two names for one file.
func (r *rig) oneFile(a, b string) bool {
	r.write(a, "")
	_, err := os.Lstat(r.path(b))
	r.check(os.Remove(r.path(a)))
	return err == nil
}

// In CI the disk of the macOS job ignores case.
func (r *rig) ignoresCase() bool { return r.oneFile("Probe", "pROBE") }

func (r *rig) needsDiskThatIgnoresCase() {
	r.Helper()
	if !r.ignoresCase() {
		r.Skip("this disk tells upper and lower case apart")
	}
}

// Another computer changes only the case of a file and of folders. Nothing else may be deleted, here or there.
func TestCaseChangesOnTheServer(t *testing.T) {
	r := newRig(t)
	r.needsDiskThatIgnoresCase()
	before, after := "\u00c9t\u00e9.txt", "E\u0301te\u0301.txt" // the same letters in the other Unicode form
	if !r.oneFile(before, after) {
		after = "\u00e9t\u00e9.txt" // Windows disks tell the forms apart, but not the case of these letters
	}
	for _, p := range []string{"Foo.txt", "Docs/Old/a.txt", "Docs/gone.txt", before} {
		r.dav.put(p, p)
	}
	r.mustSync()
	for _, p := range []string{"Foo.txt", "Docs", before} {
		r.dav.rm(p)
	}
	r.dav.put("foo.txt", "Foo.txt")
	r.dav.put("docs/old/a.txt", "Docs/Old/a.txt")
	r.dav.put(after, before)
	r.write("Docs/Old/new.txt", "new")
	for range 3 {
		r.mustSync()
	}
	want := []string{after, "docs/", "docs/old/", "docs/old/a.txt", "docs/old/new.txt", "foo.txt"}
	slices.Sort(want)
	if got := r.dav.tree(); got != strings.Join(want, " ") {
		t.Fatalf("server %q, want %q", got, want)
	}
	for _, p := range []string{"Foo.txt", "Docs/Old/a.txt", before} {
		if got := r.read(p); got != p {
			t.Fatalf("local %s has %q", p, got)
		}
	}
	if !slices.Equal(r.trashed, []string{"gone.txt"}) { // the only file that was deleted there
		t.Fatalf("trashed %v", r.trashed)
	}
	r.wantConflicts()

	// The files stay in sync under their new names.
	r.write("Foo.txt", "edited")
	r.check(os.Remove(r.path("Docs/Old/a.txt")))
	r.mustSync()
	if got := r.dav.read("foo.txt") + "|" + r.dav.read("docs/old/a.txt"); got != "edited|<absent>" {
		t.Fatalf("server has %s", got)
	}
}

func TestCaseChangesHere(t *testing.T) {
	r := newRig(t)
	r.needsDiskThatIgnoresCase()
	r.dav.put("Foo.txt", "foo")
	r.dav.put("Docs/a.txt", "a")
	r.mustSync()
	for _, p := range [][2]string{{"Foo.txt", "foo.txt"}, {"Docs", "docs"}} {
		// In two steps, because Linux ignores a direct rename in a folder that ignores case.
		r.check(os.Rename(r.path(p[0]), r.path("between")))
		r.check(os.Rename(r.path("between"), r.path(p[1])))
	}
	r.write("foo.txt", "edited")
	r.mustSync()
	r.mustSync()
	if got, want := r.tree()+" | "+r.dav.tree(), "docs/ docs/a.txt foo.txt | Docs/ Docs/a.txt Foo.txt"; got != want || r.dav.read("Foo.txt") != "edited" {
		t.Fatalf("got %q, want %q", got, want)
	}
	r.wantConflicts()
}

// The server has two names that some disks take for one. None of the two files may overwrite or delete the other.
func TestTwoNamesOnTheServer(t *testing.T) {
	r := newRig(t)
	ignores := r.ignoresCase()
	r.write("keep.txt", "k")
	r.dav.put("a.txt", "small")
	r.dav.put("docs/x.txt", "x")
	r.mustSync()
	r.dav.put("A.txt", "BIG")
	r.dav.put("Docs/y.txt", "y")
	r.mustSync()
	if !ignores {
		r.wantTree("A.txt Docs/ Docs/y.txt a.txt docs/ docs/x.txt keep.txt")
		r.check(os.Remove(r.path("a.txt")))
		r.check(os.Remove(r.path("A.txt")))
		r.mustSync()
		r.wantTree("Docs/ Docs/y.txt docs/ docs/x.txt keep.txt")
		r.wantConflicts()
		return
	}
	held := []string{"A.txt: not synced: " + errSameName.Error(), "Docs: not synced: " + errSameName.Error()}
	r.wantConflicts(held...)
	r.write("a.txt", "edited")
	r.write("docs/new.txt", "new")
	r.mustSync()
	r.wantConflicts(held...)
	if got := r.dav.read("a.txt") + r.dav.read("A.txt") + r.dav.read("docs/new.txt") + r.dav.read("Docs/y.txt"); got != "editedBIGnewy" {
		t.Fatalf("server has %s", got)
	}

	// Deleting the synced one here deletes only that one there, and makes room for the other.
	r.check(os.Remove(r.path("a.txt")))
	r.check(os.RemoveAll(r.path("docs")))
	r.mustSync()
	r.mustSync()
	r.wantTree("A.txt Docs/ Docs/y.txt keep.txt")
	r.wantConflicts()
	if got := r.read("A.txt"); got != "BIG" || len(r.trashed) != 0 {
		t.Fatalf("A.txt has %q, trashed %v", got, r.trashed)
	}
}

// The server has "Docs" and "docs", and only the first is synced here. A file moved into it is not the one in the other folder.
func TestMoveIntoFolderWithTwin(t *testing.T) {
	for _, spelling := range []string{"Docs", "docs"} { // how this disk writes the synced folder
		t.Run(spelling, func(t *testing.T) {
			r := newRig(t)
			r.needsDiskThatIgnoresCase()
			r.dav.put("Docs/x.txt", "x")
			r.dav.put("a.txt", "moved")
			r.mustSync()
			r.check(os.Rename(r.path("Docs"), r.path("between")))
			r.check(os.Rename(r.path("between"), r.path(spelling)))
			r.dav.put("docs/a.txt", "other")
			r.check(os.Rename(r.path("a.txt"), r.path("Docs/a.txt")))
			r.mustSync()
			r.mustSync()
			if got, want := r.dav.tree(), "Docs/ Docs/a.txt Docs/x.txt docs/ docs/a.txt"; got != want {
				t.Fatalf("server %q, want %q", got, want)
			}
			if got := r.dav.read("Docs/a.txt") + "|" + r.dav.read("docs/a.txt"); got != "moved|other" {
				t.Fatalf("server has %s", got)
			}
		})
	}
}

// Versions before this check gave both names a history. The one that is not synced has to lose it, or it is deleted later.
func TestTwoNamesWithHistory(t *testing.T) {
	r := newRig(t)
	r.needsDiskThatIgnoresCase()
	r.write("keep.txt", "k")
	r.dav.put("A.txt", "same")
	r.dav.put("Docs/x.txt", "same")
	r.mustSync()
	r.dav.put("a.txt", "same")
	r.dav.put("docs/x.txt", "same")
	db, err := openMappingDB(t.Context(), r.m.ID)
	r.check(err)
	defer db.Close()
	for _, p := range []string{"a.txt", "docs/x.txt"} {
		r.check(saveBaseline(t.Context(), db, r.m.ID, p, r.dav.nodes[p].etag, fmt.Sprintf("%x", sha256.Sum256([]byte("same")))))
	}
	_, err = db.ExecContext(t.Context(), "INSERT INTO folders(mapping_id,path) VALUES(?,'docs')", r.m.ID)
	r.check(err)
	r.mustSync()
	r.check(os.Remove(r.path("A.txt")))
	r.check(os.RemoveAll(r.path("Docs")))
	r.mustSync()
	r.mustSync()
	r.wantTree("a.txt docs/ docs/x.txt keep.txt")
}

func TestUnselectedFolderWithSelectedTwin(t *testing.T) {
	r := newRig(t)
	r.needsDiskThatIgnoresCase()
	r.check(os.Mkdir(r.path("Docs"), 0755))
	if got := unselectedLocal(r.local, []FolderNode{{Rel: "Docs", Checked: true}, {Rel: "docs"}}); len(got) != 0 {
		t.Fatalf("would move %v to the trash, which is the selected folder", got)
	}
}

// "Photos" and "photos" can be one folder. Then it holds no second sync folder, and is not trashed with another one.
func TestOverlapAsksTheDisk(t *testing.T) {
	r := newRig(t)
	one := r.ignoresCase()
	dir := t.TempDir()
	upper, lower := filepath.Join(dir, "Photos"), filepath.Join(dir, "photos")
	r.check(os.MkdirAll(upper, 0755))
	r.check(os.MkdirAll(lower, 0755))
	r.check(addMapping(t.Context(), r.a.ID, "a", upper))
	if err := addMapping(t.Context(), r.a.ID, "b", filepath.Join(upper, "2023")); err == nil {
		t.Error("two sync folders overlap")
	}
	if err := addMapping(t.Context(), r.a.ID, "c", filepath.Join(lower, "2024")); (err != nil) != one {
		t.Errorf("one folder %t, second sync folder in it: %v", one, err)
	}
	if got := overlapsAny(lower, []string{upper}); got != one {
		t.Errorf("one folder %t, overlap %t", one, got)
	}
}
