package client

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// node changes the server without giving a new ETag to any folder, as a change on its disk does.
// The file gets the ETag etag, and nil data removes it.
func (f *fakeDAV) node(p, etag string, data *string, sum string) {
	f.Lock()
	defer f.Unlock()
	if data == nil {
		delete(f.nodes, p)
		return
	}
	f.nodes[p] = &davNode{data: *data, etag: etag, sum: sum}
}

// freezeFolders returns a function that gives all folders their ETags of now again.
func (f *fakeDAV) freezeFolders() func() {
	f.Lock()
	defer f.Unlock()
	tags := map[string]string{}
	for p, n := range f.nodes {
		if n.dir {
			tags[p] = n.etag
		}
	}
	return func() {
		f.Lock()
		defer f.Unlock()
		for p, etag := range tags {
			if n := f.nodes[p]; n != nil {
				n.etag = etag
			}
		}
	}
}

// move renames a file or folder on the server.
func (f *fakeDAV) move(from, to string) {
	f.Lock()
	defer f.Unlock()
	moved := map[string]*davNode{}
	for p, n := range f.nodes {
		if p == from || strings.HasPrefix(p, from+"/") {
			moved[to+strings.TrimPrefix(p, from)] = n
		}
	}
	f.set(from, nil)
	for _, p := range slices.Sorted(maps.Keys(moved)) { // parents first
		f.set(p, moved[p])
	}
}

// listings returns the folders listed since the last onRequest, sorted. The check of the server before each run is one "".
func (r *rig) listings() []string {
	var out []string
	for _, line := range r.dav.requests("PROPFIND") {
		out = append(out, strings.TrimSpace(strings.TrimPrefix(line, "PROPFIND")))
	}
	slices.Sort(out)
	return out
}

func (r *rig) wantListings(want ...string) {
	r.Helper()
	if got := r.listings(); !slices.Equal(got, want) {
		r.Fatalf("listed %q, want %q", got, want)
	}
}

func TestCompareWithoutDownload(t *testing.T) {
	sha1sum := func(s string) string { h := sha1.Sum([]byte(s)); return hex.EncodeToString(h[:]) }
	sha256sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	for _, c := range []struct {
		name, server, sum string
		gets              int
		equal             bool
	}{
		{"equal with SHA1", "mine", "SHA1:" + sha1sum("mine") + " MD5:x ADLER32:y", 0, true},
		{"equal with SHA256", "mine", "sha256:" + strings.ToUpper(sha256sum("mine")), 0, true},
		{"SHA1 differs", "that", "SHA1:" + sha1sum("that"), 0, false},
		{"SHA256 differs", "that", "SHA1:" + sha1sum("mine") + " SHA256:" + sha256sum("that"), 0, false},
		{"other size", "longer", "", 0, false},
		{"not hex", "mine", "SHA1:" + strings.Repeat("z", 40), 1, true},
		{"too short", "that", "SHA1:abcd SHA256:" + sha1sum("that"), 1, false},
		{"only weak ones", "mine", "MD5:0123 ADLER32:4567", 1, true},
		{"no checksum", "that", "", 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			r.dav.put("a", c.server)
			r.dav.nodes["a"].sum = c.sum
			r.write("a", "mine")
			r.dav.onRequest(nil)
			r.mustSync()
			if gets := r.dav.requests("GET"); len(gets) != c.gets {
				t.Fatalf("downloads %q, want %d", gets, c.gets)
			}
			if c.equal {
				r.wantConflicts()
				r.dav.onRequest(nil)
				r.mustSync()
				if got := r.dav.requests(); len(got) != 0 {
					t.Fatalf("the next sync sent %q", got)
				}
				return
			}
			r.wantConflicts("a: local file already exists")
			if r.read("a") != "mine" || r.dav.read("a") != c.server {
				t.Fatal("a version changed")
			}
		})
	}
}

func TestQuickRunListsOnlyWhatChanged(t *testing.T) {
	r := newRig(t)
	for i := range 50 {
		r.dav.put(fmt.Sprintf("d%d/sub/a", i), "a")
	}
	r.mustSync()

	r.write("d1/sub/a", "edited")
	r.dav.onRequest(nil)
	r.quickSync()
	r.wantListings("", "") // the check of the server, then the root
	if got := r.dav.requests(); !slices.Equal(got, []string{"PUT d1/sub/a"}) {
		t.Fatalf("sent %q", got)
	}
	// The upload gave new ETags to the folders above the file.
	r.dav.onRequest(nil)
	r.quickSync()
	r.wantListings("", "", "d1", "d1/sub")
	r.dav.onRequest(nil)
	r.quickSync()
	r.wantListings("", "")
	if got := r.dav.requests(); len(got) != 0 {
		t.Fatalf("sent %q", got)
	}
	r.dav.onRequest(nil)
	r.mustSync()
	if got := len(r.listings()); got != 102 {
		t.Fatalf("a complete run listed %d times, want 102", got)
	}
}

func TestQuickRunFindsServerChanges(t *testing.T) {
	r := newRig(t)
	for _, p := range []string{"a/b/c/change", "a/b/c/delete", "a/b/c/rename", "a/b/old/x", "z/same"} {
		r.dav.put(p, p)
	}
	r.mustSync()
	r.dav.put("a/b/c/new", "new")
	r.dav.put("a/b/c/change", "changed")
	r.dav.rm("a/b/c/delete")
	r.dav.move("a/b/c/rename", "a/b/c/renamed")
	r.dav.put("a/b/n/f", "f")
	r.dav.rm("a/b/old")
	r.dav.onRequest(nil)
	r.quickSync()
	r.wantListings("", "", "a", "a/b", "a/b/c", "a/b/n") // z is unchanged
	r.wantTree("a/ a/b/ a/b/c/ a/b/c/change a/b/c/new a/b/c/renamed a/b/n/ a/b/n/f z/ z/same")
	if got := r.read("a/b/c/change") + " " + r.read("a/b/c/renamed"); got != "changed a/b/c/rename" {
		t.Fatal(got)
	}
	slices.Sort(r.trashed)
	if !slices.Equal(r.trashed, []string{"delete", "rename", "x"}) {
		t.Fatalf("trashed %v", r.trashed)
	}
	r.wantConflicts()
}

// A server that keeps the ETags of folders shows a quick run old lists. Nothing may get lost by that.
func TestQuickRunNeverDeletesFromAnOldList(t *testing.T) {
	r := newRig(t)
	for _, name := range []string{"edit", "gone", "plain", "del"} {
		r.dav.put("d/"+name, name+" 1")
	}
	r.mustSync()
	// This run stores the list of "d" and then adds to it, and the server keeps the old ETags.
	thaw := r.dav.freezeFolders()
	r.write("d/up", "u1")
	r.check(os.Mkdir(r.path("d/made"), 0755))
	r.mustSync()
	thaw()

	r.dav.onRequest(nil)
	r.quickSync()
	r.wantListings("", "") // the old list of "d" was used
	if got := r.dav.requests(); len(got) != 0 || len(r.trashed) != 0 || r.read("d/up") != "u1" {
		t.Fatalf("sent %q, trashed %v", got, r.trashed)
	}
	if info, err := os.Stat(r.path("d/made")); err != nil || !info.IsDir() {
		t.Fatal("the new folder was removed", err)
	}

	// The same with changes on the disk of the server and here.
	disk := "disk"
	r.dav.node("d/edit", `"disk1"`, &disk, "")
	r.dav.node("d/added", `"disk2"`, &disk, "")
	r.dav.node("d/gone", "", nil, "")
	r.dav.node("d/plain", "", nil, "")
	r.dav.node("d/del", `"disk3"`, &disk, "")
	r.write("d/edit", "local edit")
	r.write("d/gone", "local gone")
	r.write("d/up", "u2, local")
	r.check(os.Remove(r.path("d/del")))
	r.quickSync()
	if len(r.trashed) != 0 {
		t.Fatalf("trashed %v", r.trashed)
	}
	for p, want := range map[string]string{"d/edit": "local edit", "d/gone": "local gone", "d/plain": "plain 1", "d/up": "u2, local"} {
		if got := r.read(p); got != want {
			t.Errorf("local %s %q, want %q", p, got, want)
		}
	}
	for p, want := range map[string]string{"d/edit": "disk", "d/added": "disk", "d/del": "disk", "d/gone": "<absent>", "d/up": "u1"} {
		if got := r.dav.read(p); got != want {
			t.Errorf("server %s %q, want %q", p, got, want)
		}
	}

	r.mustSync()
	if !slices.Equal(r.trashed, []string{"plain"}) || r.read("d/added") != "disk" || r.dav.read("d/up") != "u2, local" {
		t.Fatalf("trashed %v, added %q, up %q", r.trashed, r.read("d/added"), r.dav.read("d/up"))
	}
	r.wantConflicts("d/del: local file was deleted after the remote version changed; remote file preserved",
		"d/edit: both sides changed", "d/gone: remote file was deleted; local changes preserved")
}

// An old checksum must not make the local file the new baseline: the server may have another version by now.
func TestQuickRunConfirmsEqualWithTheServer(t *testing.T) {
	r := newRig(t)
	sum := func(s string) string { h := sha1.Sum([]byte(s)); return "SHA1:" + hex.EncodeToString(h[:]) }
	old, disk := "v1", "v3"
	r.dav.put("d/x", "other")
	r.dav.node("d/f", `"f1"`, &old, sum(old))
	r.write("d/f", "v2")
	r.mustSync()
	r.wantConflicts("d/f: local file already exists")
	r.dav.node("d/f", `"f3"`, &disk, sum(disk))
	r.write("d/f", old)
	r.quickSync()
	r.mustSync()
	if got := r.read("d/f"); got != old {
		t.Fatalf("local file replaced by %q", got)
	}
	r.wantConflicts("d/f: local file already exists")
}

func TestQuickRunKeepsRulesConflictsAndErrors(t *testing.T) {
	r := newRig(t)
	r.check((Service{}).SaveExclusions(r.m.ID, "*.log"))
	r.dav.put("d/a.log", "log")
	r.dav.put("d/c", "theirs")
	r.dav.put("d/locked", "locked")
	r.dav.put("bad/f", "f")
	r.write("d/c", "mine")
	r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, p string) bool {
		if q.Method == "GET" && p == "d/locked" || q.Method == "PROPFIND" && p == "bad" {
			w.WriteHeader(403)
			return true
		}
		return false
	})
	want := []string{"bad: not synced: the server answered 403 Forbidden", "d/c: local file already exists",
		"d/locked: not synced: the server answered 403 Forbidden"}
	r.mustSync()
	r.wantConflicts(want...)
	r.dav.onRequest(r.dav.hook)
	r.quickSync()
	r.wantConflicts(want...)
	r.wantListings("", "", "bad") // the failed list is asked for again, the other one is not

	r.check((Service{}).SaveExclusions(r.m.ID, ""))
	r.quickSync()
	if r.read("d/a.log") != "log" {
		t.Fatal("no longer excluded, but not downloaded")
	}
	r.check((Service{}).SaveExclusions(r.m.ID, "*.log"))
	r.write("d/a.log", "edited")
	r.quickSync()
	if r.dav.read("d/a.log") != "log" {
		t.Fatal("excluded file uploaded")
	}
	r.wantConflicts(want...)
}

// decoded undoes the escapes of the addresses: a server may write ";" as it is, childURL writes "%3B".
func decoded(entries []remoteFile) []remoteFile {
	out := slices.Clone(entries)
	for i := range out {
		if u, err := url.Parse(out[i].URL); err == nil {
			out[i].URL = u.Scheme + "://" + u.Host + u.Path
		}
	}
	return out
}

func TestStoredListingsKeepSpecialNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not allow these names")
	}
	r := newRig(t)
	names := []string{"a b", "100% %41", "#1", "what?", "a+b", "Grüße", "x: y", "semi;co,ma", "q&a=@$"}
	for _, dir := range names {
		for _, file := range names {
			r.dav.put(dir+"/in "+dir+"/"+file+".bin", file)
		}
	}
	r.check((Service{}).SaveExclusions(r.m.ID, "*.bin"))
	r.mustSync()

	ctx := context.Background()
	db, err := openMappingDB(ctx, r.m.ID)
	r.check(err)
	defer db.Close()
	stored, err := loadListings(ctx, db, r.m.ID)
	r.check(err)
	if len(stored) != 2*len(names) {
		t.Fatalf("%d stored lists, want %d", len(stored), 2*len(names))
	}
	root := r.m.Remote + "/"
	for rel, l := range stored {
		target, err := childURL(root, rel)
		r.check(err)
		fresh, _, err := listFolder(ctx, davClient, r.a, []byte("secret"), root, target+"/")
		r.check(err)
		slices.SortFunc(fresh, func(a, b remoteFile) int { return strings.Compare(path.Base(a.Rel), path.Base(b.Rel)) })
		got, ok := storedEntries(root, rel, l.entries)
		if !ok || !slices.Equal(decoded(got), decoded(fresh)) {
			t.Fatalf("%s\nstored %+v\nfresh  %+v", rel, got, fresh)
		}
	}

	// The downloads take their addresses from the stored lists.
	r.check((Service{}).SaveExclusions(r.m.ID, ""))
	r.dav.onRequest(nil)
	r.quickSync()
	r.wantListings("", "")
	for _, dir := range names {
		for _, file := range names {
			if got := r.read(dir + "/in " + dir + "/" + file + ".bin"); got != file {
				t.Fatalf("%s/%s: %q", dir, file, got)
			}
		}
	}
	r.wantConflicts()
}

func TestListingKeepsRequestsBusy(t *testing.T) {
	r := newRig(t)
	for i := range 20 {
		r.dav.put(fmt.Sprintf("d%02d/a", i), "a")
	}
	var mu sync.Mutex
	active, most, others, held := 0, 0, 0, 0
	four, rest := make(chan struct{}), make(chan struct{})
	wait := func(c chan struct{}, what string) {
		select {
		case <-c:
		case <-time.After(10 * time.Second):
			t.Error(what)
		}
	}
	r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, p string) bool {
		if q.Method != "PROPFIND" || p == "" {
			return false
		}
		mu.Lock()
		active++
		if active > most {
			if most = active; most == listWorkers {
				close(four)
			}
		}
		hold := p != "d00" && held < listWorkers-1
		if hold {
			held++
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			defer mu.Unlock()
			active--
			if p != "d00" {
				if others++; others == 19 {
					close(rest)
				}
			}
		}()
		if p == "d00" {
			wait(rest, "a slow folder holds up the others")
		} else if hold {
			wait(four, "fewer requests at once than workers")
		}
		return false
	})
	r.mustSync()
	mu.Lock()
	defer mu.Unlock()
	if most != listWorkers {
		t.Fatalf("%d requests at once, want %d", most, listWorkers)
	}
}

// marker returns the start time of an unfinished full listing, "" if there is none.
func (r *rig) marker() string {
	r.Helper()
	db, err := openMappingDB(r.Context(), r.m.ID)
	r.check(err)
	defer db.Close()
	var value string
	if err := db.QueryRow("SELECT value FROM state WHERE key='listing_started'").Scan(&value); !errors.Is(err, sql.ErrNoRows) {
		r.check(err)
	}
	return value
}

// interrupt runs a full sync that loses the server when it asks for the folder at.
func (r *rig) interrupt(at string) {
	r.Helper()
	r.dav.onRequest(func(w http.ResponseWriter, _ *http.Request, p string) bool {
		if p == at {
			dropConnection(w)
			return true
		}
		return false
	})
	if _, err := r.sync(); err == nil {
		r.Fatal("the sync went on")
	}
	if r.marker() == "" {
		r.Fatal("no marker after an interrupted listing")
	}
	r.dav.onRequest(nil)
}

// chain is a rig whose folders are listed one after the other.
func chain(t *testing.T) *rig {
	r := newRig(t)
	r.dav.put("a/b/f", "f")
	r.dav.put("a/b/c/d/g", "g")
	return r
}

func TestInterruptedListingResumes(t *testing.T) {
	for _, how := range []string{"connection lost", "canceled"} {
		t.Run(how, func(t *testing.T) {
			r := chain(t)
			if how == "canceled" {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r.dav.onRequest(func(_ http.ResponseWriter, _ *http.Request, p string) bool {
					if p == "a/b/c" {
						cancel()
					}
					return false
				})
				if _, err := syncMappingWithOptions(ctx, r.m, r.a, syncOptions{}); err != context.Canceled {
					t.Fatal(err)
				}
				r.wantConflicts()
			} else {
				r.interrupt("a/b/c")
			}
			r.dav.put("a/new", "new") // changes "a", not "a/b"
			r.dav.onRequest(nil)
			r.mustSync()
			r.wantListings("", "", "a", "a/b/c", "a/b/c/d")
			r.wantTree("a/ a/b/ a/b/c/ a/b/c/d/ a/b/c/d/g a/b/f a/new")
			if got := r.marker(); got != "" {
				t.Fatal("marker after a complete listing:", got)
			}
			r.dav.onRequest(nil)
			r.mustSync()
			r.wantListings("", "", "a", "a/b", "a/b/c", "a/b/c/d")
		})
	}
}

func TestResumedListingNeverDeletesFromAnOldList(t *testing.T) {
	r := chain(t)
	r.mustSync()
	r.interrupt("a/b/c")
	r.dav.node("a/b/f", "", nil, "") // no folder gets a new ETag
	r.mustSync()
	r.wantListings("", "", "a/b/c", "a/b/c/d")
	if got := r.dav.requests(); len(got) != 0 || len(r.trashed) != 0 || r.read("a/b/f") != "f" {
		t.Fatalf("sent %q, trashed %v", got, r.trashed)
	}
	r.dav.onRequest(nil)
	r.mustSync()
	r.wantListings("", "", "a", "a/b", "a/b/c", "a/b/c/d")
	if !slices.Equal(r.trashed, []string{"f"}) || r.dav.read("a/b/f") != "<absent>" {
		t.Fatalf("trashed %v", r.trashed)
	}
	r.wantConflicts()
}

func TestOldListingMarkerStartsOver(t *testing.T) {
	for name, value := range map[string]any{
		"old":     time.Now().Add(-25 * time.Hour).Unix(),
		"future":  time.Now().Add(time.Hour).Unix(),
		"garbage": "yesterday",
	} {
		t.Run(name, func(t *testing.T) {
			r := chain(t)
			r.interrupt("a/b/c")
			db, err := openMappingDB(r.Context(), r.m.ID)
			r.check(err)
			_, err = db.Exec("UPDATE state SET value=? WHERE key='listing_started'", value)
			r.check(err)
			r.check(db.Close())
			r.mustSync()
			r.wantListings("", "", "a", "a/b", "a/b/c", "a/b/c/d")
		})
	}
}

func TestQuickRunBeforeAResume(t *testing.T) {
	r := chain(t)
	r.interrupt("a/b/c")
	started := r.marker()
	r.quickSync()
	r.wantListings("", "", "a/b/c", "a/b/c/d")
	if got := r.marker(); got != started {
		t.Fatalf("a quick run changed the marker from %s to %q", started, got)
	}
	r.dav.put("a/b/c/new", "new")
	r.dav.onRequest(nil)
	r.mustSync()
	r.wantListings("", "", "a", "a/b", "a/b/c")
	if r.read("a/b/c/new") != "new" || r.marker() != "" {
		t.Fatal("the resume did not complete")
	}
	r.quickSync()
	if got := r.marker(); got != "" {
		t.Fatal("a quick run set the marker:", got)
	}
}

func TestListingIsSavedAsItGoes(t *testing.T) {
	r := newRig(t)
	r.dav.Lock()
	for i := range listingSaveFolders + 100 {
		r.dav.set(fmt.Sprintf("d%03d", i), &davNode{dir: true})
	}
	r.dav.Unlock()
	var asked, saved atomic.Int64
	r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, p string) bool {
		// By now all but the requests of the other workers are answered.
		if q.Method == "PROPFIND" && p != "" && asked.Add(1) == listingSaveFolders+listWorkers {
			db, err := openMappingDB(context.Background(), r.m.ID)
			if err != nil {
				t.Error(err)
				return false
			}
			defer db.Close()
			stored, err := loadListings(context.Background(), db, r.m.ID)
			if err != nil {
				t.Error(err)
			}
			saved.Store(int64(len(stored)))
		}
		return false
	})
	r.mustSync()
	if got := saved.Load(); got < listingSaveFolders {
		t.Fatalf("%d lists saved during the listing", got)
	}
}

// Random edits on both sides with few names, so that they collide, and a quick run after each round.
func TestQuickRunsWithRandomEdits(t *testing.T) {
	const seed = 1
	t.Run(fmt.Sprint("seed", seed), func(t *testing.T) { randomQuickRuns(t, seed, 30) })
}

func randomQuickRuns(t *testing.T, seed int64, rounds int) {
	r := newRig(t)
	random := rand.New(rand.NewSource(seed))
	var steps []string
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("seed %d:\n%s", seed, strings.Join(steps, "\n"))
		}
	})
	// files returns the content of every file at or below p in a local folder.
	files := func(p string) map[string]string {
		out := map[string]string{}
		filepath.WalkDir(p, func(name string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				data, err := os.ReadFile(name)
				r.check(err)
				rel, _ := filepath.Rel(p, name)
				out[filepath.ToSlash(rel)] = string(data)
			}
			return nil
		})
		return out
	}
	trashed := map[string]bool{}
	trashItem = func(p string) error {
		for _, content := range files(p) {
			trashed[content] = true
		}
		return os.RemoveAll(p)
	}
	serverFiles := func() map[string]string {
		r.dav.Lock()
		defer r.dav.Unlock()
		out := map[string]string{}
		for p, n := range r.dav.nodes {
			if !n.dir {
				out[p] = n.data
			}
		}
		return out
	}
	gone := map[string]bool{} // contents that one side deleted or replaced
	version := 0
	next := func() (string, time.Time) {
		version++
		return fmt.Sprintf("content %d", version), time.Unix(1_000_000_000+int64(version), 0)
	}
	pick := func() string {
		parts := make([]string, 1+random.Intn(3))
		for i := range parts {
			parts[i] = string("abc"[random.Intn(3)])
		}
		return strings.Join(parts, "/")
	}
	// existing returns one of the files and folders of a side.
	existing := func(tree string) string {
		all := slices.DeleteFunc(strings.Fields(tree), func(p string) bool { return p == "keep" })
		if len(all) == 0 {
			return ""
		}
		return strings.TrimSuffix(all[random.Intn(len(all))], "/")
	}
	writeLocal := func(rel, content string, when time.Time) {
		p := r.path(rel)
		old, err := os.ReadFile(p)
		if os.MkdirAll(filepath.Dir(p), 0755) != nil || os.WriteFile(p, []byte(content), 0644) != nil {
			return // a folder is in the way
		}
		r.check(os.Chtimes(p, when, when)) // the same size and date would look unchanged
		if err == nil {
			gone[string(old)] = true
		}
		steps = append(steps, "local write "+rel+" = "+content)
	}
	writeServer := func(rel, content string, when time.Time) {
		r.dav.Lock()
		defer r.dav.Unlock()
		for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
			if n := r.dav.nodes[dir]; n != nil && !n.dir {
				return
			}
		}
		if n := r.dav.nodes[rel]; n != nil {
			if n.dir {
				return
			}
			gone[n.data] = true
		}
		sum := ""
		if random.Intn(2) == 0 {
			h := sha1.Sum([]byte(content))
			sum = "SHA1:" + hex.EncodeToString(h[:])
		}
		r.dav.set(rel, &davNode{data: content, mtime: when, sum: sum})
		steps = append(steps, "server write "+rel+" = "+content)
	}
	edit := func() {
		local := random.Intn(2) == 0
		side, tree := "server", r.dav.tree()
		if local {
			side, tree = "local", r.tree()
		}
		old := existing(tree)
		switch kind := random.Intn(10); {
		case kind < 3 || old == "": // new or changed file
			rel := pick()
			if old != "" && kind == 0 {
				rel = old
			}
			content, when := next()
			if local {
				writeLocal(rel, content, when)
			} else {
				writeServer(rel, content, when)
			}
		case kind == 3: // the same new file on both sides
			content, when := next()
			rel := pick()
			writeLocal(rel, content, when)
			writeServer(rel, content, when)
		case kind == 4:
			rel := pick()
			if local {
				if os.MkdirAll(r.path(rel), 0755) != nil {
					return
				}
			} else {
				r.dav.Lock()
				defer r.dav.Unlock()
				for dir := rel; dir != "."; dir = path.Dir(dir) {
					if n := r.dav.nodes[dir]; n != nil && !n.dir {
						return
					}
				}
				if r.dav.nodes[rel] != nil {
					return
				}
				r.dav.set(rel, &davNode{dir: true})
			}
			steps = append(steps, side+" mkdir "+rel)
		case kind < 7: // delete
			if local {
				for _, content := range files(r.path(old)) {
					gone[content] = true
				}
				r.check(os.RemoveAll(r.path(old)))
			} else {
				for p, content := range serverFiles() {
					if p == old || strings.HasPrefix(p, old+"/") {
						gone[content] = true
					}
				}
				r.dav.rm(old)
			}
			steps = append(steps, side+" delete "+old)
		default: // rename or move, to a free place
			to := pick()
			if to == old || strings.HasPrefix(to, old+"/") {
				return
			}
			if local {
				if _, err := os.Lstat(r.path(to)); err == nil || os.MkdirAll(filepath.Dir(r.path(to)), 0755) != nil {
					return
				}
				if os.Rename(r.path(old), r.path(to)) != nil {
					return
				}
			} else {
				for dir := path.Dir(to); dir != "."; dir = path.Dir(dir) {
					if d := r.dav.read(dir); d != "<absent>" && d != "" {
						return
					}
				}
				if r.dav.read(to) != "<absent>" {
					return
				}
				r.dav.move(old, to)
			}
			steps = append(steps, side+" move "+old+" to "+to)
		}
	}
	server := func() string { return fmt.Sprintf("%s %q", r.dav.tree(), serverFiles()) }
	listed := func() []string {
		rows, err := conflicts(context.Background())
		r.check(err)
		var out []string
		for _, c := range rows {
			out = append(out, c.Path+": "+c.Reason)
		}
		slices.Sort(out)
		return out
	}
	localState := func() string { return fmt.Sprintf("%s %q", r.tree(), files(r.local)) }

	r.write("keep", "keep") // without any synced file left, a run asks what happened
	r.mustSync()
	quickLists, allLists, late := 0, 0, 0
	for round := range rounds {
		steps = append(steps, fmt.Sprintf("--- round %d", round))
		for range 1 + random.Intn(4) {
			edit()
		}
		before := slices.Concat(slices.Collect(maps.Values(files(r.local))), slices.Collect(maps.Values(serverFiles())))
		r.dav.onRequest(nil)
		steps = append(steps, "quick run: "+r.quickSync())
		quickLists += len(r.listings())
		after := maps.Clone(trashed)
		for _, side := range []map[string]string{files(r.local), serverFiles()} {
			for _, content := range side {
				after[content] = true
			}
		}
		for _, content := range before {
			if !gone[content] && !after[content] {
				t.Fatalf("round %d: %q is lost", round, content)
			}
		}
		tree, local, remote, rows := r.tree(), localState(), server(), listed()
		r.dav.onRequest(nil)
		r.mustSync()
		allLists += len(r.listings())
		if got := r.dav.requests(); len(got) != 0 {
			t.Fatalf("round %d: the complete run sent %q", round, got)
		}
		if got := server(); got != remote {
			t.Fatalf("round %d: the complete run changed the server\n%s\nto\n%s", round, remote, got)
		}
		// No new conflict, and one only goes away together with the removal below.
		got := listed()
		if slices.ContainsFunc(got, func(c string) bool { return !slices.Contains(rows, c) }) || len(got) < len(rows) && localState() == local {
			t.Fatalf("round %d: the complete run changed the conflicts\n%q\nto\n%q", round, rows, got)
		}
		// One difference is on purpose: a quick run removes nothing here because of an old list. So the complete
		// run may remove what the server does not have, and nothing else.
		left := strings.Fields(r.tree())
		onServer := strings.Fields(r.dav.tree())
		for _, p := range left {
			if !slices.Contains(strings.Fields(tree), p) {
				t.Fatalf("round %d: the complete run added %s", round, p)
			}
		}
		for _, p := range strings.Fields(tree) {
			if !slices.Contains(left, p) {
				if slices.Contains(onServer, p) {
					t.Fatalf("round %d: the complete run removed %s, which the server has", round, p)
				}
				late++
			}
		}
	}
	t.Logf("removed by a complete run only: %d", late)
	if quickLists >= allLists {
		t.Fatalf("quick runs listed %d times, complete runs %d", quickLists, allLists)
	}
}
