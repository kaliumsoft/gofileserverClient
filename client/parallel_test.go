package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// holdDownloads keeps the GET of each file that hold names until the run cancels it, and lets the answer
// come a little late. The result counts the downloads that have not ended.
func holdDownloads(t *testing.T, hold func(name string) bool) *atomic.Int32 {
	old := davClient.Transport
	t.Cleanup(func() { davClient.Transport = old })
	var held atomic.Int32
	davClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method != "GET" || !hold(path.Base(req.URL.Path)) {
			return old.RoundTrip(req)
		}
		held.Add(1)
		defer held.Add(-1)
		select {
		case <-req.Context().Done():
		case <-time.After(10 * time.Second):
			t.Error("the download was not canceled")
		}
		time.Sleep(200 * time.Millisecond)
		return nil, req.Context().Err()
	})
	return &held
}

// waitFor waits until the local files are there. It runs on other goroutines than the test.
func (r *rig) waitFor(names ...string) {
	for _, name := range names {
		for range 2000 {
			if _, err := os.Stat(r.path(name)); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// putFiles stores f01, f02 … on the server, each with its name as content.
func (r *rig) putFiles(n int) []string {
	var names []string
	for i := 1; i <= n; i++ {
		names = append(names, fmt.Sprintf("f%02d", i))
		r.dav.put(names[i-1], names[i-1])
	}
	return names
}

func TestSmallDownloadsRunFourAtATime(t *testing.T) {
	r := newRig(t)
	for i := range 200 {
		r.dav.put(fmt.Sprintf("f%03d", i), fmt.Sprint("content ", i))
	}
	var mu sync.Mutex
	active, most := 0, 0
	count := func(delta int) {
		mu.Lock()
		defer mu.Unlock()
		active += delta
		most = max(most, active)
	}
	r.dav.onRequest(func(_ http.ResponseWriter, req *http.Request, _ string) bool {
		if req.Method == "GET" {
			count(1)
			defer count(-1)
			time.Sleep(30 * time.Millisecond)
		}
		return false
	})
	start := time.Now()
	r.mustSync()
	took := time.Since(start)
	t.Log("200 downloads with 30 ms each:", took)
	if most != 4 {
		t.Fatal("downloads at once:", most)
	}
	if took >= 200*30*time.Millisecond {
		t.Fatal("no faster than one at a time:", took)
	}
	for i := range 200 {
		if got := r.read(fmt.Sprintf("f%03d", i)); got != fmt.Sprint("content ", i) {
			t.Fatalf("f%03d: %q", i, got)
		}
	}
}

func TestLargeDownloadsRunOneByOne(t *testing.T) {
	r := newRig(t)
	old := smallDownload
	t.Cleanup(func() { smallDownload = old })
	smallDownload = 10
	for i := range 6 {
		r.dav.put(fmt.Sprint("small", i), "0123456789")
	}
	for i := range 3 {
		r.dav.put(fmt.Sprint("large", i), "0123456789a")
		r.dav.put(fmt.Sprint("unknown", i), "u")
		r.dav.nodes[fmt.Sprint("unknown", i)].noSize = true
	}
	var mu sync.Mutex
	small, alone, mostSmall, withOthers := 0, 0, 0, 0
	r.dav.onRequest(func(_ http.ResponseWriter, req *http.Request, p string) bool {
		if req.Method != "GET" {
			return false
		}
		n := &alone
		if strings.HasPrefix(p, "small") {
			n = &small
		}
		mu.Lock()
		*n++
		mostSmall = max(mostSmall, small)
		if alone > 0 {
			withOthers = max(withOthers, alone+small-1)
		}
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		*n--
		mu.Unlock()
		return false
	})
	r.mustSync()
	if mostSmall != 4 || withOthers != 0 {
		t.Fatalf("small at once %d, requests beside a large one %d", mostSmall, withOthers)
	}
	if got := len(r.dav.requests("GET")); got != 12 {
		t.Fatal("downloads:", got)
	}
}

func TestLostConnectionDuringParallelDownloads(t *testing.T) {
	r := newRig(t)
	names := r.putFiles(9)
	r.dav.onRequest(func(w http.ResponseWriter, req *http.Request, p string) bool {
		if req.Method != "GET" || p != "f03" {
			return false
		}
		time.Sleep(200 * time.Millisecond)
		dropConnection(w)
		return true
	})
	held := holdDownloads(t, func(name string) bool { return name > "f03" })
	_, err := r.sync()
	if !isConnectionLoss(err) || errors.Is(err, context.Canceled) {
		t.Fatal("error:", err)
	}
	if n := held.Load(); n != 0 {
		t.Fatal("returned while downloads ran:", n)
	}
	sent := len(r.dav.requests("GET"))
	time.Sleep(100 * time.Millisecond)
	if got := len(r.dav.requests("GET")); got != sent {
		t.Fatal("downloads after the run:", r.dav.requests("GET"))
	}
	if got := r.tree(); got != "f01 f02" { // no temp files either
		t.Fatal("local:", got)
	}
	r.wantConflicts()

	davClient.Transport = davTransport()
	r.dav.onRequest(nil)
	r.mustSync()
	got := r.dav.requests("GET")
	slices.Sort(got)
	var want []string
	for _, name := range names[2:] {
		want = append(want, "GET "+name)
	}
	if !slices.Equal(got, want) {
		t.Fatal("next run downloaded:", got)
	}
}

func TestPauseDuringParallelDownloads(t *testing.T) {
	r := newRig(t)
	r.putFiles(9)
	db, err := openMappingDB(context.Background(), r.m.ID)
	r.check(err)
	defer db.Close()
	conn, err := db.Conn(context.Background())
	r.check(err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Three files arrive while the history cannot be written, and the user pauses before it can.
	var once sync.Once
	paused := make(chan struct{})
	r.dav.onRequest(func(_ http.ResponseWriter, req *http.Request, _ string) bool {
		if req.Method != "GET" {
			return false
		}
		once.Do(func() {
			if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
				t.Error(err)
			}
			go func() {
				defer close(paused)
				r.waitFor("f01", "f02", "f03")
				time.Sleep(50 * time.Millisecond)
				cancel()
				time.Sleep(50 * time.Millisecond)
				if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
					t.Error(err)
				}
			}()
		})
		return false
	})
	held := holdDownloads(t, func(name string) bool { return name > "f03" })
	_, err = syncMappingWithOptions(ctx, r.m, r.a, syncOptions{})
	if err != context.Canceled {
		t.Fatal("error:", err)
	}
	<-paused
	if n := held.Load(); n != 0 {
		t.Fatal("returned while downloads ran:", n)
	}
	if got := r.tree(); got != "f01 f02 f03" {
		t.Fatal("local:", got)
	}
	r.check(conn.Close()) // the database has one connection only
	entries, err := baselineEntries(context.Background(), db, r.m.ID)
	r.check(err)
	if len(entries) != 3 {
		t.Fatal("history:", entries)
	}
	r.wantConflicts()
}

func TestRefusedDownloadLeavesTheOthers(t *testing.T) {
	r := newRig(t)
	names := r.putFiles(10)
	r.dav.onRequest(func(w http.ResponseWriter, req *http.Request, p string) bool {
		if req.Method == "GET" && p == "f03" {
			w.WriteHeader(403)
			return true
		}
		return false
	})
	if msg := r.mustSync(); !strings.Contains(msg, "9 downloaded") || !strings.HasSuffix(msg, "1"+notSyncedSuffix) {
		t.Fatal(msg)
	}
	r.wantConflicts("f03: " + notSyncedPrefix + "the server answered 403 Forbidden")
	if got := r.tree(); got != strings.Join(slices.DeleteFunc(names, func(n string) bool { return n == "f03" }), " ") {
		t.Fatal("local:", got)
	}
}

// Files a to d are in flight while e, f and z/h wait in the list.
func TestLocalChangeWhileDownloadWaitsOrRuns(t *testing.T) {
	r := newRig(t)
	r.dav.put("f", "version 1")
	r.mustSync()
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "z/h"} {
		r.dav.put(name, "server "+name)
	}
	outside := t.TempDir()
	var waiting, running sync.Once
	r.dav.onRequest(func(_ http.ResponseWriter, req *http.Request, p string) bool {
		if req.Method != "GET" {
			return false
		}
		if p < "e" {
			waiting.Do(func() {
				os.WriteFile(r.path("e"), []byte("local e"), 0644)
				os.WriteFile(r.path("f"), []byte("local f"), 0644)
				if os.Remove(r.path("z")) != nil || os.Symlink(outside, r.path("z")) != nil {
					t.Error("cannot make the link")
				}
			})
		}
		if p == "g" {
			running.Do(func() { os.WriteFile(r.path("g"), []byte("local g"), 0644) })
		}
		return false
	})
	r.mustSync()
	changed := ": local file changed while the remote version downloaded; both kept"
	link := ": " + notSyncedPrefix + errSpecialFile.Error()
	r.wantConflicts("e"+changed, "f"+changed, "g"+changed, "z"+link, "z/h"+link)
	for _, name := range []string{"e", "f", "g"} {
		if r.read(name) != "local "+name || r.dav.read(name) != "server "+name {
			t.Fatal(name, r.read(name), r.dav.read(name))
		}
	}
	if written, _ := os.ReadDir(outside); len(written) != 0 {
		t.Fatal("written outside of the sync folder:", written)
	}
	if temp, _ := filepath.Glob(r.path(tempPrefix + "*")); len(temp) != 0 {
		t.Fatal(temp)
	}
}

func TestMovedFileArrivesBeforeTheOldOneIsTrashed(t *testing.T) {
	r := newRig(t)
	r.dav.put("old/x", "moved")
	r.dav.put("old/y", "also moved")
	r.mustSync()
	old := smallDownload
	t.Cleanup(func() { smallDownload = old })
	smallDownload = 5 // one of the two waits for the second round
	r.dav.rm("old/x")
	r.dav.rm("old/y")
	r.dav.put("new/x", "moved")
	r.dav.put("new/y", "also moved")
	trash := trashItem
	trashItem = func(p string) error {
		if r.read("new/x") != "moved" || r.read("new/y") != "also moved" {
			t.Error("trashed before the new copy arrived:", p)
		}
		return trash(p)
	}
	r.dav.onRequest(func(_ http.ResponseWriter, req *http.Request, _ string) bool {
		if req.Method == "GET" {
			time.Sleep(50 * time.Millisecond)
		}
		return false
	})
	r.mustSync()
	if len(r.trashed) != 2 {
		t.Fatal("trashed:", r.trashed)
	}
}

func TestProgressOfParallelDownloads(t *testing.T) {
	r := newRig(t)
	names := r.putFiles(8)
	// The first answer comes when the others are done, so those end while an older one still runs.
	firstLast := func(_ http.ResponseWriter, req *http.Request, p string) bool {
		if req.Method == "GET" && p == "f01" {
			r.waitFor(names[1:]...)
		}
		return false
	}
	r.dav.onRequest(firstLast)
	var busy sync.Mutex
	var reports []string // no lock of its own, like the queue's activity: the race detector checks the calls
	activity := func(text string) {
		if !busy.TryLock() {
			t.Error("two progress calls at once")
			return
		}
		defer busy.Unlock()
		if strings.Contains(text, "\nDownloading ") {
			reports = append(reports, text)
			time.Sleep(time.Millisecond)
		}
	}
	_, err := syncMappingWithOptions(context.Background(), r.m, r.a, syncOptions{activity: activity})
	r.check(err)
	if len(reports) < 2 {
		t.Fatal("no progress:", reports)
	}
	for _, text := range reports {
		if !strings.HasPrefix(text, "f01\n") || !strings.HasSuffix(text, "\n1 of 8 files") {
			t.Fatalf("not the oldest download: %q", reports)
		}
	}

	// With many files, the reported one only moves on.
	for i := range 60 {
		r.dav.put(fmt.Sprintf("g%02d", i), "g")
	}
	r.dav.onRequest(nil)
	reports = nil
	_, err = syncMappingWithOptions(context.Background(), r.m, r.a, syncOptions{activity: activity})
	r.check(err)
	var numbers []int
	for _, text := range reports {
		number, _, _ := strings.Cut(text[strings.LastIndexByte(text, '\n')+1:], " of 60 files")
		n, err := strconv.Atoi(number)
		r.check(err)
		numbers = append(numbers, n)
	}
	if len(numbers) == 0 || !slices.IsSorted(numbers) {
		t.Fatal("reported downloads:", numbers)
	}

	// The CLI gets a last line for every file, the ones that ran beside an older one too.
	for _, name := range []string{"h01", "h02", "h03"} {
		r.dav.put(name, name)
	}
	r.dav.onRequest(func(_ http.ResponseWriter, req *http.Request, p string) bool {
		if req.Method == "GET" && p == "h01" {
			r.waitFor("h02", "h03")
		}
		return false
	})
	var output bytes.Buffer // not safe for two writers at once
	_, err = syncMappingWithOptions(context.Background(), r.m, r.a, syncOptions{progress: true, verbose: true, output: &output})
	r.check(err)
	for i, name := range []string{"h01", "h02", "h03"} {
		line := fmt.Sprintf("\rDownloading %d of 3 · %s · Downloading 3 B of 3 B at ", i+1, name)
		if !strings.Contains(output.String(), line) {
			t.Fatalf("no last line for %s in %q", name, output.String())
		}
	}
}

// The CLI shows progress on its board, which prints each change as a line when it is not a terminal.
func TestBoardShowsEveryDownload(t *testing.T) {
	r := newRig(t)
	names := r.putFiles(3)
	r.dav.onRequest(func(_ http.ResponseWriter, req *http.Request, p string) bool {
		if req.Method == "GET" && p == "f01" {
			r.waitFor(names[1:]...)
		}
		return false
	})
	var output bytes.Buffer
	results, err := syncAllWithOptions(context.Background(), syncOptions{progress: true, output: &output})
	r.check(err)
	if syncFailures(results) != 0 {
		t.Fatal(results)
	}
	for _, name := range names {
		if !strings.Contains(output.String(), name+" · Downloading 3 B of 3 B at ") {
			t.Fatalf("no last line for %s in %q", name, output.String())
		}
	}
}
