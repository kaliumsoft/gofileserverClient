package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gofileserverclient/storage"
)

func shaOf(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }

// rows counts the rows of a table in the database of the folder id.
func (r *rig) rows(id, table string) int {
	r.Helper()
	db, err := openMappingDB(r.Context(), id)
	r.check(err)
	defer db.Close()
	rows, err := storage.QueryRows(r.Context(), db, "SELECT COUNT(*) FROM "+table)
	r.check(err)
	return int(rows[0][0].(int64))
}

// rewrite changes a file without changing its size or date, so only reading it shows the change.
func (r *rig) rewrite(rel, data string) {
	r.Helper()
	info, err := os.Stat(r.path(rel))
	r.check(err)
	r.write(rel, data)
	r.check(os.Chtimes(r.path(rel), info.ModTime(), info.ModTime()))
}

func TestServerChangeKeepsOnlyHashCache(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	r.write("a.txt", "alpha")
	r.write("d/b.txt", "bravo")
	r.write("c.txt", "local")
	r.dav.put("c.txt", "other")
	r.check((Service{}).SaveExclusions(r.m.ID, "skip"))
	r.mustSync()
	r.mustSync() // the folder d is listed from the second sync on
	old := r.m.ID
	for _, table := range []string{"baseline", "conflicts", "conflict_versions", "listings", "filestat"} {
		if r.rows(old, table) == 0 {
			t.Fatalf("test needs rows in %s", table)
		}
	}

	// The same files on another server, which lists checksums.
	for name, data := range map[string]string{"a.txt": "alpha", "d/b.txt": "bravo"} {
		r.dav.nodes[name].sum = "SHA256:" + shaOf(data)
	}
	moved := httptest.NewServer(r.dav)
	defer moved.Close()
	r.check(saveAccount(ctx, r.a.ID, moved.URL, "test", "secret", nil))
	as, err := accounts(ctx)
	r.check(err)
	r.a = as[0]
	defer deleteCredential(r.a.ID)
	ms, err := mappings(ctx)
	r.check(err)
	r.m = ms[0]
	if r.m.ID == old || len(r.m.Exclusions) != 1 {
		t.Fatal(r.m)
	}
	for _, table := range []string{"baseline", "conflicts", "conflict_versions", "listings", "listed_files", "folders"} {
		if table != "listed_files" && r.rows(r.m.ID, table) != 0 {
			t.Fatalf("%s was carried over", table)
		}
	}
	if r.rows(r.m.ID, "state WHERE key<>'legacy_migrated'") != 0 {
		t.Fatal("state was carried over")
	}
	if got := r.rows(r.m.ID, "filestat"); got != 3 {
		t.Fatalf("filestat rows: %d", got)
	}
	// Reading a.txt now would show a conflict.
	r.rewrite("a.txt", "ALPHA")
	r.check(setPaused(ctx, r.m.ID, false))
	r.m.Paused = false
	r.dav.onRequest(nil)
	if msg := r.mustSync(); msg != "3 files listed · 0 downloaded, 0 uploaded, 0 deleted, 1 conflicts" {
		t.Fatal(msg)
	}

	// Another remote folder with the same local one keeps the cache too; another local folder does not.
	id, err := saveMapping(ctx, r.m.ID, r.a.ID, "s2", r.local)
	r.check(err)
	if r.rows(id, "filestat") != 3 || r.rows(id, "baseline") != 0 {
		t.Fatal("same local folder")
	}
	id, err = saveMapping(ctx, id, r.a.ID, "s2", t.TempDir())
	r.check(err)
	if r.rows(id, "filestat") != 0 {
		t.Fatal("cache of another local folder was carried over")
	}
}

func TestFirstSyncWithListedChecksumsDownloadsNothing(t *testing.T) {
	r := newRig(t)
	for i := range 20 {
		name, data := fmt.Sprintf("f%02d", i), fmt.Sprintf("data %02d", i)
		r.write(name, data)
		r.dav.put(name, data)
		r.dav.nodes[name].sum = "SHA256:" + shaOf(data)
	}
	r.dav.onRequest(nil)
	if msg := r.mustSync(); msg != "20 files listed · 0 downloaded, 0 uploaded, 0 deleted, 0 conflicts" {
		t.Fatal(msg)
	}
	if got := r.dav.requests(); len(got) != 0 {
		t.Fatal(got)
	}
	if r.rows(r.m.ID, "baseline") != 20 {
		t.Fatal("baselines missing")
	}
}

// gate counts the GET requests that run at once, and holds them until want of them are there.
type gate struct {
	sync.Mutex
	active, most int
	open         chan struct{}
}

func (g *gate) enter(want int) {
	g.Lock()
	g.active++
	g.most = max(g.most, g.active)
	if g.active == want {
		select {
		case <-g.open:
		default:
			close(g.open)
		}
	}
	g.Unlock()
	select {
	case <-g.open:
		time.Sleep(20 * time.Millisecond) // time for one too many to arrive
	case <-time.After(5 * time.Second):
	}
	g.Lock()
	g.active--
	g.Unlock()
}

func TestFirstSyncComparesSeveralFilesAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		small int64
		want  int
	}{{"small", 100, downloadWorkers}, {"large", 1, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			old := smallDownload
			defer func() { smallDownload = old }()
			smallDownload = tc.small
			r := newRig(t)
			for i := range 8 {
				name, data := fmt.Sprintf("f%d", i), fmt.Sprintf("data %d", i)
				r.write(name, data)
				r.dav.put(name, data)
			}
			r.write("same-size", "local")
			r.dav.put("same-size", "other")
			r.write("other-size", "local")
			r.dav.put("other-size", "something else")
			g := &gate{open: make(chan struct{})}
			r.dav.onRequest(func(w http.ResponseWriter, req *http.Request, p string) bool {
				if req.Method == "GET" {
					g.enter(tc.want)
				}
				return false
			})
			var shown []string
			msg, err := syncMappingWithOptions(t.Context(), r.m, r.a, syncOptions{activity: func(text string) { shown = append(shown, text) }})
			r.check(err)
			if msg != "10 files listed · 0 downloaded, 0 uploaded, 0 deleted, 2 conflicts" {
				t.Fatal(msg)
			}
			if g.most != tc.want {
				t.Fatalf("%d GETs at once, want %d", g.most, tc.want)
			}
			if got := r.dav.requests("GET other-size"); len(got) != 0 {
				t.Fatal("fetched although the sizes differ")
			}
			for _, name := range []string{"same-size", "other-size"} {
				if got := r.reason(name); got != "local file already exists" {
					t.Fatalf("%s: %q", name, got)
				}
			}
			// The number in the status line never goes back.
			last := 0
			for _, text := range shown {
				var n int
				if i := strings.Index(text, "Checking remote file "); i >= 0 {
					fmt.Sscanf(text[i:], "Checking remote file %d", &n)
					if n < last {
						t.Fatalf("status went back from %d: %q", last, shown)
					}
					last = n
				}
			}
		})
	}
}

func (r *rig) reason(rel string) string {
	r.Helper()
	db, err := openMappingDB(r.Context(), r.m.ID)
	r.check(err)
	defer db.Close()
	listed, err := loadConflicts(r.Context(), db, r.m.ID)
	r.check(err)
	return listed[rel].reason
}

func TestCancelledComparisonWritesNoResults(t *testing.T) {
	r := newRig(t)
	for i := range 8 {
		name := fmt.Sprintf("f%d", i)
		r.write(name, "local")
		r.dav.put(name, "other")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var mu sync.Mutex
	started := 0
	r.dav.onRequest(func(w http.ResponseWriter, req *http.Request, p string) bool {
		if req.Method != "GET" {
			return false
		}
		mu.Lock()
		started++
		if started == downloadWorkers {
			cancel()
		}
		mu.Unlock()
		select {
		case <-req.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("request not cancelled")
		}
		return true
	})
	_, err := syncMappingWithOptions(ctx, r.m, r.a, syncOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, table := range []string{"baseline", "conflicts", "conflict_versions"} {
		if n := r.rows(r.m.ID, table); n != 0 {
			t.Fatalf("%d rows in %s", n, table)
		}
	}
	if got := r.dav.requests("GET"); len(got) != downloadWorkers {
		t.Fatal(got)
	}
}

// checksums records the OC-Checksum of each upload.
func (r *rig) checksums() func(string) string {
	sent := map[string]string{}
	r.dav.onRequest(func(w http.ResponseWriter, req *http.Request, p string) bool {
		if req.Method == "PUT" {
			r.dav.Lock()
			sent[p] = req.Header.Get("OC-Checksum")
			r.dav.Unlock()
		}
		return false
	})
	return func(p string) string {
		r.dav.Lock()
		defer r.dav.Unlock()
		return sent[p]
	}
}

func TestUploadSendsChecksum(t *testing.T) {
	r := newRig(t)
	sent := r.checksums()
	r.write("new", "first")
	r.write("empty", "")
	r.mustSync()
	if sent("new") != "SHA256:"+shaOf("first") || sent("empty") != "SHA256:"+shaOf("") || r.dav.read("empty") != "" {
		t.Fatal(sent("new"), sent("empty"))
	}
	r.write("new", "second version")
	r.mustSync()
	if sent("new") != "SHA256:"+shaOf("second version") || r.dav.read("new") != "second version" {
		t.Fatal(sent("new"), sent("empty"))
	}
	// An empty body has no last bytes to hold back, so a wrong hash is not even sent.
	sent = r.checksums()
	_, st, err := upload(t.Context(), davClient, r.a, []byte("secret"), r.m.Remote+"/x", r.path("empty"), "*", shaOf("x"), nil)
	r.check(err)
	if st.hash != shaOf("") || sent("x") != "" || len(r.dav.requests()) != 1 {
		t.Fatal(st, sent("x"), r.dav.requests())
	}
}

// put is what the server got of one upload.
type putSeen struct {
	checksum string
	cut      bool // the body ended early
}

func TestUploadOfFileChangedAfterHashing(t *testing.T) {
	for _, size := range []int{5, 1 << 20} {
		for _, existing := range []bool{false, true} {
			for _, longer := range []bool{false, true} {
				t.Run(fmt.Sprint(size, existing, longer), func(t *testing.T) {
					r := newRig(t)
					if existing {
						r.write("f", "server")
						r.mustSync()
					}
					hashed := strings.Repeat("a", size)
					changed := strings.Repeat("a", size-1) + "b" // same size and date
					if longer {
						changed += "c"
					}
					puts := make(chan putSeen, 3)
					r.dav.onRequest(func(w http.ResponseWriter, req *http.Request, p string) bool {
						if req.Method != "PUT" {
							return false
						}
						body, err := io.ReadAll(req.Body)
						puts <- putSeen{req.Header.Get("OC-Checksum"), err != nil || int64(len(body)) != req.ContentLength}
						if err != nil {
							w.WriteHeader(400)
							return true
						}
						req.Body = io.NopCloser(bytes.NewReader(body))
						return false
					})
					r.write("f", hashed)
					once := false
					msg, err := syncMappingWithOptions(t.Context(), r.m, r.a, syncOptions{activity: func(text string) {
						if !once && strings.Contains(text, "Uploading at 0 B/s") {
							once = true
							r.rewrite("f", changed) // after the hash, before the file is sent
						}
					}})
					r.check(err)
					if !once || msg != "1 files listed · 0 downloaded, 1 uploaded, 0 deleted, 0 conflicts" && msg != "0 files listed · 0 downloaded, 1 uploaded, 0 deleted, 0 conflicts" {
						t.Fatal(once, msg)
					}
					var got []putSeen
					for range 2 {
						select {
						case seen := <-puts:
							got = append(got, seen)
						case <-time.After(5 * time.Second):
							t.Fatal("uploads seen:", got)
						}
					}
					// The server can finish with the cut request after the second one.
					slices.SortFunc(got, func(a, b putSeen) int { return strings.Compare(b.checksum, a.checksum) })
					if want := []putSeen{{"SHA256:" + shaOf(hashed), true}, {"", false}}; !slices.Equal(got, want) {
						t.Fatal(got)
					}
					if r.dav.read("f") != changed {
						t.Fatal("server does not have the new content")
					}
					db, err := openMappingDB(t.Context(), r.m.ID)
					r.check(err)
					defer db.Close()
					base, err := baselineEntries(t.Context(), db, r.m.ID)
					r.check(err)
					stats, err := loadFileStats(t.Context(), db, r.m.ID)
					r.check(err)
					if len(base) != 1 || base[0].Hash != shaOf(changed) || stats["f"].hash != shaOf(changed) {
						t.Fatal("history does not have the sent bytes", base, stats)
					}
					r.dav.onRequest(nil)
					if msg := r.mustSync(); msg != "1 files listed · 0 downloaded, 0 uploaded, 0 deleted, 0 conflicts" || len(r.dav.requests()) != 0 {
						t.Fatal(msg, r.dav.requests())
					}
				})
			}
		}
	}
}
