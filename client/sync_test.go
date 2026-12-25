package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type hook = func(w http.ResponseWriter, r *http.Request, p string) bool

// answer makes a hook that gives every request for one path the same status.
func answer(method, target string, status int) hook {
	return func(w http.ResponseWriter, r *http.Request, p string) bool {
		if r.Method != method || p != target {
			return false
		}
		w.WriteHeader(status)
		return true
	}
}

func TestSyncBothWays(t *testing.T) {
	r := newRig(t)
	r.dav.put("docs/server.txt", "s1")
	r.dav.put("keep.txt", "k")
	r.write("local/new.txt", "l1")
	r.mustSync()
	r.wantTree("docs/ docs/server.txt keep.txt local/ local/new.txt")

	r.write("docs/server.txt", "edited here")
	r.dav.put("local/new.txt", "edited there")
	r.mustSync()
	if got := r.dav.read("docs/server.txt") + "|" + r.read("local/new.txt"); got != "edited here|edited there" {
		t.Fatalf("edits not exchanged: %s", got)
	}
	r.dav.onRequest(nil)
	r.mustSync()
	if got := r.dav.requests(); len(got) != 0 {
		t.Fatalf("a sync without changes sent %v", got)
	}

	r.check(os.Remove(r.path("docs/server.txt")))
	r.dav.rm("local/new.txt")
	r.mustSync()
	r.wantTree("docs/ keep.txt local/")
	if !slices.Equal(r.trashed, []string{"new.txt"}) {
		t.Fatalf("trashed %v", r.trashed)
	}
	r.wantConflicts()
}

// Fix the choice on one conflict and look at both sides, the copy and the trash.
func TestConflictChoices(t *testing.T) {
	for _, c := range []struct{ action, result, copy, trashed string }{
		{resolveKeepLocal, "mine", "<absent>", ""},
		{resolveKeepRemote, "theirs", "<absent>", "a.txt"},
		{resolveKeepBoth, "theirs", "mine", ""},
	} {
		t.Run(c.action, func(t *testing.T) {
			r := newRig(t)
			r.dav.put("a.txt", "old")
			r.mustSync()
			r.write("a.txt", "mine")
			r.dav.put("a.txt", "theirs")
			r.mustSync()
			r.wantConflicts("a.txt: both sides changed")
			r.check((Service{}).ResolveConflicts(r.m.ID, []string{"a.txt"}, c.action))
			r.waitIdle()
			r.wantConflicts()
			if local, server := r.read("a.txt"), r.dav.read("a.txt"); local != c.result || server != c.result {
				t.Errorf("local %q, server %q, want %q", local, server, c.result)
			}
			if here, there := r.read("a (local copy).txt"), r.dav.read("a (local copy).txt"); here != c.copy || there != c.copy {
				t.Errorf("copy: local %q, server %q, want %q", here, there, c.copy)
			}
			if got := strings.Join(r.trashed, " "); got != c.trashed {
				t.Errorf("trashed %q, want %q", got, c.trashed)
			}
			r.dav.onRequest(nil)
			r.mustSync()
			if got := r.dav.requests(); len(got) != 0 {
				t.Errorf("the next sync sent %v", got)
			}
		})
	}
}

// A choice that fails changes nothing and stays visible. One that met a lost connection waits for the next run.
func TestConflictChoiceFails(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "theirs")
	r.write("a.txt", "mine")
	r.mustSync()
	r.wantConflicts("a.txt: local file already exists")
	works := trashItem
	trashItem = func(string) error { return errors.New("no trash on this disk") }
	r.check((Service{}).ResolveConflicts(r.m.ID, []string{"a.txt"}, resolveKeepRemote))
	r.waitIdle()
	r.wantConflicts("a.txt: choice not applied: local file could not be moved to trash: no trash on this disk")
	if r.read("a.txt") != "mine" {
		t.Fatal("local version lost")
	}
	trashItem = works

	defer clearBackoff(r.m.ID)
	r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method == "GET" {
			dropConnection(w)
		}
		return q.Method == "GET"
	})
	r.check((Service{}).ResolveConflicts(r.m.ID, []string{"a.txt"}, resolveKeepRemote))
	r.waitIdle()
	if r.read("a.txt") != "mine" || len(r.trashed) != 0 {
		t.Fatal("local version moved before the server's version was here")
	}
	r.dav.onRequest(nil)
	r.mustSync()
	r.wantConflicts()
	if r.read("a.txt") != "theirs" {
		t.Fatal("the choice was forgotten")
	}
}

// A file that is still being copied goes up as far as announced, and completely with the next sync.
func TestUploadOfChangingFile(t *testing.T) {
	const size = 8 << 20 // more than the connection buffers
	for name, change := range map[string]func(r *rig){
		"grows": func(r *rig) {
			f, err := os.OpenFile(r.path("a.mov"), os.O_APPEND|os.O_WRONLY, 0)
			r.check(err)
			_, err = f.WriteString("more")
			r.check(errors.Join(err, f.Close()))
		},
		"shrinks":   func(r *rig) { r.check(os.Truncate(r.path("a.mov"), 1000)) },
		"rewritten": func(r *rig) { r.write("a.mov", strings.Repeat("b", size)) }, // empty for a moment
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.write("a.mov", strings.Repeat("a", size))
			var once sync.Once
			r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, _ string) bool {
				if q.Method == "PUT" {
					once.Do(func() { change(r) })
				}
				return false
			})
			msg := r.mustSync()
			if name == "shrinks" {
				r.wantConflicts("a.mov: not synced: local file changed during the transfer")
				if !strings.HasSuffix(msg, ", 1 not synced") {
					t.Errorf("result %q", msg)
				}
			}
			r.mustSync()
			r.wantConflicts()
			if r.dav.read("a.mov") != r.read("a.mov") {
				t.Fatal("the server has a cut-off file")
			}
		})
	}
}

func TestRenamedFolderIsUploadedBeforeDeleting(t *testing.T) {
	r := newRig(t)
	r.dav.put("2024/a.raw", "AAAA")
	r.dav.put("2024/b.raw", "BB")
	r.dav.put("keep.txt", "k")
	r.mustSync()
	r.check(os.Rename(r.path("2024"), r.path("2025")))

	r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method == "PUT" {
			dropConnection(w)
		}
		return q.Method == "PUT"
	})
	if _, err := r.sync(); !isConnectionLoss(err) {
		t.Fatalf("want a lost connection, got %v", err)
	}
	if got := r.dav.tree(); got != "2024/ 2024/a.raw 2024/b.raw 2025/ keep.txt" {
		t.Fatalf("server lost its copy: %s", got)
	}

	// One file is refused: only its old name has to wait.
	r.dav.onRequest(answer("PUT", "2025/a.raw", 403))
	if msg := r.mustSync(); !strings.HasSuffix(msg, "1 deletions waiting, 1 not synced") {
		t.Errorf("result %q", msg)
	}
	r.wantConflicts("2025/a.raw: not synced: the server answered 403 Forbidden")
	if got := r.dav.tree(); got != "2024/ 2024/a.raw 2025/ 2025/b.raw keep.txt" {
		t.Fatalf("server has %s", got)
	}

	r.dav.onRequest(nil)
	r.mustSync()
	r.wantConflicts()
	r.wantTree("2025/ 2025/a.raw 2025/b.raw keep.txt")
	if got, want := r.dav.requests(), []string{"PUT 2025/a.raw", "DELETE 2024/a.raw", "DELETE 2024"}; !slices.Equal(got, want) {
		t.Fatalf("requests %v, want %v", got, want)
	}
}

// A file moved over another one is only here while that name is in conflict.
func TestMoveOverConflictKeepsOldName(t *testing.T) {
	r := newRig(t)
	r.dav.put("old.raw", "1")
	r.dav.put("new.raw", "22")
	r.mustSync()
	r.check(os.Rename(r.path("new.raw"), r.path("old.raw")))
	r.dav.put("old.raw", "333")
	r.mustSync()
	r.wantConflicts("old.raw: both sides changed")
	if r.dav.read("new.raw") != "22" {
		t.Fatal("the server lost its only copy")
	}
	// A conflict without a local change holds nothing back, even with the same content.
	r.dav.put("x.txt", "same")
	r.dav.put("y.txt", "same")
	r.mustSync()
	trashItem = func(string) error { return errors.New("no trash") }
	r.dav.rm("x.txt")
	r.check(os.Remove(r.path("y.txt")))
	r.mustSync()
	if got := r.dav.tree(); got != "new.raw old.raw" {
		t.Fatalf("server has %s", got)
	}
	r.check(os.Remove(r.path("x.txt")))
	r.check((Service{}).ResolveConflicts(r.m.ID, []string{"old.raw"}, resolveKeepLocal))
	r.waitIdle()
	r.wantTree("old.raw")
	if r.dav.read("old.raw") != "22" {
		t.Fatalf("server has %q", r.dav.read("old.raw"))
	}
}

// Nothing in a folder that the server does not list is uploaded, so the old name has to stay.
func TestMoveIntoRefusedFolderKeepsOldName(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.raw", "1")
	r.dav.put("gone.raw", "333")
	r.dav.put("keep.txt", "k")
	r.dav.put("private/b.raw", "22")
	r.mustSync()
	r.check(os.Rename(r.path("a.raw"), r.path("private/a.raw")))
	r.check(os.Remove(r.path("gone.raw")))
	r.dav.onRequest(answer("PROPFIND", "private", 403))
	if msg := r.mustSync(); !strings.HasSuffix(msg, "1 deletions waiting, 1 not synced") {
		t.Errorf("result %q", msg)
	}
	if got := r.dav.tree(); got != "a.raw keep.txt private/ private/b.raw" {
		t.Fatalf("server has %s", got)
	}
	r.dav.onRequest(nil)
	r.mustSync()
	r.wantTree("keep.txt private/ private/a.raw private/b.raw")
}

// Another computer moved a file that was edited here. Moving it back over the edited one leaves its content only here,
// so it is neither deleted on the server's request nor lost with its other name.
func TestMoveBackOverConflictKeepsTheFile(t *testing.T) {
	r := newRig(t)
	for p, data := range map[string]string{"keep.txt": "k", "a.txt": "old", "twin1": "t", "twin2": "t"} {
		r.dav.put(p, data)
	}
	r.mustSync()
	r.write("a.txt", "edited")
	r.dav.rm("a.txt")
	r.dav.put("b.txt", "old")
	r.mustSync()
	r.wantConflicts("a.txt: remote file was deleted; local changes preserved")
	r.check(os.Rename(r.path("b.txt"), r.path("a.txt")))
	// Two files with the same content, one deleted there and one here, are two deletions.
	r.dav.rm("twin1")
	r.check(os.Remove(r.path("twin2")))
	r.mustSync()
	r.mustSync()
	r.wantTree("a.txt keep.txt")
	r.wantConflicts()
	if got := r.dav.read("a.txt"); got != "old" || !slices.Equal(r.trashed, []string{"twin1"}) {
		t.Fatalf("server has %q, trashed %v", got, r.trashed)
	}
}

func TestDiskGoneDuringSyncDeletesNothing(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "a")
	r.dav.put("b/c.txt", "c")
	r.mustSync()
	_, err := syncMappingWithOptions(context.Background(), r.m, r.a, syncOptions{activity: func(text string) {
		if strings.Contains(text, "Checking remote file 1 of") {
			r.check(os.Remove(r.path("a.txt")))
			r.check(os.RemoveAll(r.path("b")))
		}
	}})
	if !errors.Is(err, errMissingLocal) {
		t.Fatalf("want errMissingLocal, got %v", err)
	}
	if got := r.dav.tree(); got != "a.txt b/ b/c.txt" {
		t.Fatalf("server has %s", got)
	}
}

// One path that cannot be synced is listed with its cause. Everything else goes on, and the entry goes away with the cause.
func TestOddPathsDoNotStopTheRun(t *testing.T) {
	const special = "not synced: symbolic link or special file"
	cases := map[string]struct {
		before func(r *rig) // runs before a first, clean sync
		break_ func(r *rig)
		want   []string
		fix    func(r *rig)
	}{
		"colon": {
			break_: func(r *rig) { r.write("Notes 10:30.txt", "n"); r.dav.put("a:b/c:d.txt", "d") },
		},
		"links": {
			break_: func(r *rig) {
				r.check(os.Symlink("fine-local.txt", r.path("link")))
				r.check(os.Symlink(os.TempDir(), r.path("folder")))
				r.dav.put("folder/x.txt", "x")
			},
			want: []string{"folder: " + special, "link: " + special},
			fix: func(r *rig) {
				r.check(os.Remove(r.path("link")))
				r.check(os.Remove(r.path("folder")))
			},
		},
		"unreadable": {
			before: func(r *rig) { r.write("lost+found/x", "x"); r.write("secret", "s") },
			break_: func(r *rig) {
				if os.Getuid() == 0 {
					r.Skip("root can read everything")
				}
				r.write("new-secret", "n")
				r.write("secret", "edited")
				for _, rel := range []string{"lost+found", "secret", "new-secret"} {
					r.check(os.Chmod(r.path(rel), 0))
				}
			},
			want: []string{"lost+found: not synced: permission denied", "new-secret: not synced: permission denied", "secret: not synced: permission denied"},
			fix: func(r *rig) {
				for _, rel := range []string{"lost+found", "secret", "new-secret"} {
					r.check(os.Chmod(r.path(rel), 0700))
				}
			},
		},
		"refused upload": {
			before: func(r *rig) { r.dav.put("shared/readme.txt", "v1") },
			break_: func(r *rig) {
				r.write("shared/readme.txt", "edited")
				r.dav.onRequest(answer("PUT", "shared/readme.txt", 403))
			},
			want: []string{"shared/readme.txt: not synced: the server answered 403 Forbidden"},
		},
		"refused folder": {
			break_: func(r *rig) {
				r.write("no/a.txt", "a")
				r.dav.onRequest(answer("MKCOL", "no", 403))
			},
			want: []string{"no: not synced: the server answered 403 Forbidden"},
		},
		// Its files are not in the list, but they are not deleted.
		"listing fails": {
			before: func(r *rig) { r.dav.put("private/a.txt", "a") },
			break_: func(r *rig) { r.dav.onRequest(answer("PROPFIND", "private", 500)) },
			want:   []string{"private: not synced: the server answered 500 Internal Server Error"},
		},
		"changes during download": {
			break_: func(r *rig) {
				r.dav.put("growing.log", "1")
				r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, p string) bool {
					if q.Method == "GET" && p == "growing.log" {
						r.dav.put(p, "more")
					}
					return false
				})
			},
			want: []string{"growing.log: not synced: it changed on the server during the sync"},
		},
		"same name": {
			break_: func(r *rig) {
				r.write("one/x.txt", "x")
				r.dav.put("one", "file")
				r.write("two", "file")
				r.dav.put("two/y.txt", "y")
			},
			want: []string{"one: not synced: a local folder has the same name as this file", "two: not synced: a local file has the same name as this folder"},
			fix: func(r *rig) {
				r.check(os.RemoveAll(r.path("one")))
				r.check(os.Remove(r.path("two")))
			},
		},
		"deleted before its upload": {
			break_: func(r *rig) {
				r.write("a-first.txt", "a")
				r.write("b-gone.txt", "b")
				r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, p string) bool {
					if q.Method == "PUT" && p == "a-first.txt" {
						os.Remove(r.path("b-gone.txt"))
					}
					return false
				})
			},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			if c.before != nil {
				c.before(r)
				r.mustSync()
			}
			c.break_(r)
			r.write("fine-local.txt", "l")
			r.dav.put("fine-server.txt", "s")
			for range 2 { // the second run must not trip over what the first one left
				msg := r.mustSync()
				r.wantConflicts(c.want...)
				if bad := fmt.Sprintf(", %d not synced", len(c.want)); len(c.want) > 0 != strings.HasSuffix(msg, bad) {
					t.Errorf("result %q", msg)
				}
			}
			if r.dav.read("fine-local.txt") != "l" || r.read("fine-server.txt") != "s" {
				t.Fatal("the other files did not sync")
			}
			if len(r.trashed) != 0 || len(r.dav.requests("DELETE")) != 0 {
				t.Fatalf("trashed %v, requests %v", r.trashed, r.dav.requests("DELETE"))
			}
			r.dav.onRequest(nil)
			if c.fix != nil {
				c.fix(r)
			}
			r.mustSync()
			r.wantConflicts()
			if local, server := r.tree(), r.dav.tree(); local != server {
				t.Fatalf("local  %q\nserver %q", local, server)
			}
		})
	}
}

func TestErrorsThatStopTheRun(t *testing.T) {
	stop := []error{
		context.Canceled, context.DeadlineExceeded, io.ErrUnexpectedEOF, errStalled,
		&url.Error{Op: "Put", URL: "u", Err: io.EOF},
		&os.PathError{Op: "write", Path: "p", Err: syscall.ENOSPC},
	}
	goOn := []error{errPrecondition, errLocalChanged, errSpecialFile, &os.PathError{Op: "open", Path: "p", Err: syscall.EACCES}}
	for _, code := range []int{401, 429, 502, 503, 504} {
		stop = append(stop, statusError("PUT", "u", &http.Response{StatusCode: code}))
	}
	for _, code := range []int{400, 403, 404, 409, 413, 423, 500, 507} {
		goOn = append(goOn, statusError("PUT", "u", &http.Response{StatusCode: code}))
	}
	for _, err := range stop {
		if !stopsSync(err) {
			t.Errorf("%v must stop the run", err)
		}
	}
	for _, err := range goOn {
		if stopsSync(err) {
			t.Errorf("%v must not stop the run", err)
		}
	}
}

func TestBadNames(t *testing.T) {
	for _, c := range []struct {
		goos, rel string
		bad       bool
	}{
		{"linux", "a/Notes 10:30.txt", false}, {"linux", "what?.txt", false}, {"linux", "end.", false}, {"linux", `a\b`, true},
		{"darwin", "a:b", false}, {"darwin", "a\x00b", true},
		{"windows", "a/b.txt", false}, {"windows", "Notes 10:30.txt", true}, {"windows", "what?/a.txt", true},
		{"windows", "dir./a.txt", true}, {"windows", "end ", true}, {"windows", `a\b`, true},
	} {
		if got := badName(c.goos, c.rel); (got != "") != c.bad {
			t.Errorf("badName(%s, %q) = %q", c.goos, c.rel, got)
		}
	}
}

// A connection that breaks in the middle of an answer is a lost connection, not a problem of that file.
func TestResetDuringDownloadStopsTheRun(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "a")
	r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method != "GET" {
			return false
		}
		c, buffer, _ := w.(http.Hijacker).Hijack()
		buffer.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npart")
		buffer.Flush()
		c.(*net.TCPConn).SetLinger(0) // closing sends a reset
		c.Close()
		return true
	})
	if _, err := r.sync(); !isConnectionLoss(err) {
		t.Fatalf("want a lost connection, got %v", err)
	}
	r.wantConflicts()
	r.dav.onRequest(nil)
	r.mustSync()
	r.wantTree("a.txt")
}

// Everything that changes while a run is busy is handled without another trigger.
func TestChangesDuringSyncRunAgain(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "a")
	r.dav.put("c.txt", "theirs")
	r.write("c.txt", "mine")
	r.mustSync()
	r.wantConflicts("c.txt: local file already exists")
	r.write("big.bin", "x")
	var once sync.Once
	r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method == "PUT" {
			once.Do(func() {
				r.write("a.txt", "edited during the run")
				r.write("later.txt", "made during the run")
				if err := (Service{}).ResolveConflicts(r.m.ID, []string{"c.txt"}, resolveKeepLocal); err != nil {
					t.Error(err)
				}
			})
		}
		return false
	})
	_, err := desktop.enqueue(context.Background(), r.m.ID)
	r.check(err)
	r.waitIdle()
	r.wantConflicts()
	if got := []string{r.dav.read("a.txt"), r.dav.read("later.txt"), r.dav.read("c.txt")}; !slices.Equal(got, []string{"edited during the run", "made during the run", "mine"}) {
		t.Fatalf("server has %q", got)
	}
}

func TestStopDropsTheRepeat(t *testing.T) {
	r := newRig(t)
	r.write("a.txt", "a")
	r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method == "PUT" {
			desktop.enqueue(context.Background(), r.m.ID)
			(Service{}).StopSync(r.m.ID)
		}
		return false
	})
	_, err := desktop.enqueue(context.Background(), r.m.ID)
	r.check(err)
	r.waitIdle()
	if n := len(r.dav.requests("PUT")); n != 1 {
		t.Fatalf("%d uploads after Stop", n)
	}
	desktop.Lock()
	defer desktop.Unlock()
	if got := desktop.status[r.m.ID].State; got != "stopped" {
		t.Fatalf("state %q", got)
	}
}

// A server may need longer than the stall limit to store a finished upload. One that never answers is still given up.
func TestSlowServerAfterUpload(t *testing.T) {
	defer func(d time.Duration) { stallTimeout = d }(stallTimeout)
	stallTimeout = 500 * time.Millisecond
	r := newRig(t)
	r.write("big.raw", strings.Repeat("x", 8<<20))
	r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method == "PUT" {
			body, _ := io.ReadAll(q.Body)
			time.Sleep(1200 * time.Millisecond)
			q.Body = io.NopCloser(bytes.NewReader(body))
		}
		return false
	})
	r.mustSync()
	r.wantTree("big.raw")

	r.write("small.txt", "x")
	r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method == "PUT" {
			io.Copy(io.Discard, q.Body)
			<-q.Context().Done()
		}
		return q.Method == "PUT"
	})
	if _, err := r.sync(); !errors.Is(err, errStalled) || !isConnectionLoss(err) {
		t.Fatalf("want a stalled transfer, got %v", err)
	}
}

// The command line gives up after a time of waiting, but every file that gets through starts that time again.
func TestRetryBudgetCountsOnlyWaiting(t *testing.T) {
	defer func(base, limit, budget time.Duration) {
		cliRetryBase, cliRetryMax, cliRetryBudget = base, limit, budget
	}(cliRetryBase, cliRetryMax, cliRetryBudget)
	cliRetryBase, cliRetryMax, cliRetryBudget = time.Millisecond, time.Millisecond, 2*time.Millisecond
	r := newRig(t)
	for i := range 6 {
		r.write(fmt.Sprintf("%d.raw", i), "x")
	}
	var puts atomic.Int32 // a retry arrives on a new connection, so on another goroutine
	r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method != "PUT" || puts.Add(1)%2 != 0 {
			return false
		}
		dropConnection(w)
		return true
	})
	_, err := syncWithRetry(context.Background(), r.m, r.a, syncOptions{}, nil)
	r.check(err)
	r.wantTree("0.raw 1.raw 2.raw 3.raw 4.raw 5.raw")

	r.write("6.raw", "x")
	r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method == "PUT" {
			dropConnection(w)
		}
		return q.Method == "PUT"
	})
	if _, err := syncWithRetry(context.Background(), r.m, r.a, syncOptions{}, nil); !isConnectionLoss(err) {
		t.Fatalf("want a lost connection, got %v", err)
	}
	if n := len(r.dav.requests("PUT")); n != 3 {
		t.Fatalf("%d tries, want 3", n)
	}
}

func TestDeletedFolders(t *testing.T) {
	r := newRig(t)
	r.dav.put("keep.txt", "k")
	r.dav.put("photos/2024/a.raw", "a")
	r.dav.put("docs/old/b.txt", "b")
	r.write("mixed/c.txt", "c")
	r.check(os.Mkdir(r.path("empty"), 0755))
	r.mustSync()
	r.wantTree("docs/ docs/old/ docs/old/b.txt empty/ keep.txt mixed/ mixed/c.txt photos/ photos/2024/ photos/2024/a.raw")

	r.dav.rm("photos")
	r.dav.rm("empty")
	r.check(os.RemoveAll(r.path("docs")))
	for range 2 {
		r.mustSync()
		r.wantTree("keep.txt mixed/ mixed/c.txt")
	}

	// A new file on the server brings the folder back.
	r.check(os.RemoveAll(r.path("mixed")))
	r.dav.put("mixed/new.txt", "n")
	r.mustSync()
	r.wantTree("keep.txt mixed/ mixed/new.txt")

	// A local edit keeps the folder here.
	r.write("mixed/new.txt", "edited")
	r.dav.rm("mixed")
	r.mustSync()
	r.wantConflicts("mixed/new.txt: remote file was deleted; local changes preserved")
	if r.tree() != "keep.txt mixed/ mixed/new.txt" || r.dav.tree() != "keep.txt" {
		t.Fatalf("local %q, server %q", r.tree(), r.dav.tree())
	}
	r.check((Service{}).ResolveConflicts(r.m.ID, []string{"mixed/new.txt"}, resolveKeepLocal))
	r.waitIdle()
	r.wantTree("keep.txt mixed/ mixed/new.txt")

	// A file that the rules keep out of the sync keeps the server's folder.
	r.check((Service{}).SaveExclusions(r.m.ID, "*.bak"))
	r.dav.put("mixed/x.bak", "x")
	r.check(os.RemoveAll(r.path("mixed")))
	for range 2 {
		r.mustSync()
		if r.tree() != "keep.txt" || r.dav.tree() != "keep.txt mixed/ mixed/x.bak" {
			t.Fatalf("local %q, server %q", r.tree(), r.dav.tree())
		}
	}
}

// Without a record of the last complete run, a folder on one side is a new one. This is the first run after an update.
func TestUnknownFoldersAreNotDeleted(t *testing.T) {
	r := newRig(t)
	r.dav.put("keep.txt", "k")
	r.dav.put("here/a.txt", "a")
	r.dav.put("there/b.txt", "b")
	r.mustSync()
	db, err := openMappingDB(context.Background(), r.m.ID)
	r.check(err)
	_, err = db.Exec("DELETE FROM folders")
	r.check(err)
	r.check(db.Close())
	r.dav.rm("here")
	r.check(os.RemoveAll(r.path("there")))
	r.mustSync()
	r.wantTree("here/ keep.txt there/")
}

func TestLostReplyIsNoConflict(t *testing.T) {
	r := newRig(t)
	r.dav.put("doc.txt", "v1")
	r.mustSync()
	r.write("doc.txt", "v2")
	loseReplies := func() {
		r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, p string) bool {
			if q.Method != "PUT" {
				return false
			}
			body, _ := io.ReadAll(q.Body)
			r.dav.put(p, string(body))
			dropConnection(w)
			return true
		})
	}
	loseReplies()
	if _, err := r.sync(); !isConnectionLoss(err) {
		t.Fatalf("want a lost connection, got %v", err)
	}
	r.mustSync()
	r.wantConflicts()

	// The same with a choice: the server has the chosen version, but no longer the reviewed one.
	r.dav.onRequest(nil)
	r.write("doc.txt", "mine")
	r.dav.put("doc.txt", "theirs")
	r.mustSync()
	r.wantConflicts("doc.txt: both sides changed")
	loseReplies()
	defer clearBackoff(r.m.ID)
	r.check((Service{}).ResolveConflicts(r.m.ID, []string{"doc.txt"}, resolveKeepLocal))
	r.waitIdle()
	r.mustSync()
	r.wantConflicts()
	if got := r.dav.read("doc.txt"); got != "mine" {
		t.Fatalf("server has %q", got)
	}
}

// A choice is void when a side changes after it was made. Nothing is overwritten, and the list says so.
func TestOutdatedChoice(t *testing.T) {
	r := newRig(t)
	r.dav.put("a.txt", "theirs")
	r.write("a.txt", "mine")
	r.mustSync()
	var once sync.Once
	r.dav.onRequest(func(_ http.ResponseWriter, _ *http.Request, _ string) bool {
		once.Do(func() { r.dav.put("a.txt", "newer") })
		return false
	})
	r.check((Service{}).ResolveConflicts(r.m.ID, []string{"a.txt"}, resolveKeepLocal))
	r.waitIdle()
	r.wantConflicts("a.txt: choice not applied: changed since you reviewed it; review again")
	if local, server := r.read("a.txt"), r.dav.read("a.txt"); local != "mine" || server != "newer" {
		t.Fatalf("local %q, server %q", local, server)
	}
}

func TestDatesAndPermissions(t *testing.T) {
	r := newRig(t)
	date := func(year int) time.Time { return time.Date(year, 5, 1, 10, 0, 0, 0, time.UTC) }
	check := func(rel string, mode os.FileMode, year int) {
		t.Helper()
		info, err := os.Stat(r.path(rel))
		r.check(err)
		if info.Mode() != mode || !info.ModTime().Equal(date(year)) {
			t.Errorf("%s: %v %v, want %v %v", rel, info.Mode(), info.ModTime().UTC(), mode, date(year))
		}
	}
	serverHas := func(rel, data string, year int) {
		r.dav.Lock()
		defer r.dav.Unlock()
		r.dav.set(rel, &davNode{data: data, mtime: date(year)})
	}
	r.write("run.sh", "1")
	r.check(os.Chmod(r.path("run.sh"), 0755))
	r.check(os.Chtimes(r.path("run.sh"), date(2019), date(2019)))
	r.mustSync()
	if got := r.dav.nodes["run.sh"].mtime; !got.Equal(date(2019)) {
		t.Errorf("server has date %v", got)
	}

	serverHas("run.sh", "2", 2020)
	serverHas("new.txt", "n", 2021)
	r.mustSync()
	check("run.sh", 0755, 2020)
	check("new.txt", 0600, 2021)

	r.write("run.sh", "mine")
	serverHas("run.sh", "theirs", 2022)
	r.mustSync()
	r.check((Service{}).ResolveConflicts(r.m.ID, []string{"run.sh"}, resolveKeepRemote))
	r.waitIdle()
	check("run.sh", 0755, 2022)
}

// Both versions of an open conflict are known, so the server's file is not fetched again until one of them changes.
func TestOpenConflictIsComparedOnce(t *testing.T) {
	r := newRig(t)
	r.dav.put("v.mov", "them") // as long as "mine", so only a download tells them apart
	r.write("v.mov", "mine")
	for range 3 {
		r.mustSync()
		r.wantConflicts("v.mov: local file already exists")
	}
	if n := len(r.dav.requests("GET")); n != 1 {
		t.Fatalf("%d downloads, want 1", n)
	}
	r.dav.put("v.mov", "mine")
	r.mustSync()
	r.wantConflicts()

	// This reason comes without a comparison, so the next run still has to make one.
	r.dav.put("v.mov", "same")
	r.dav.onRequest(func(_ http.ResponseWriter, q *http.Request, _ string) bool {
		if q.Method == "GET" {
			r.write("v.mov", "same")
		}
		return false
	})
	r.mustSync()
	r.wantConflicts("v.mov: local file changed while the remote version downloaded; both kept")
	r.dav.onRequest(nil)
	r.mustSync()
	r.wantConflicts()
}

// The hash of a transfer is stored, so the next sync does not read the file.
// The test swaps the content under the same size and date, which only a read could notice.
func TestTransferredFilesAreNotReadAgain(t *testing.T) {
	r := newRig(t)
	r.write("up.txt", "AAAA")
	r.dav.put("down.txt", "BBBB")
	r.mustSync()
	for _, rel := range []string{"up.txt", "down.txt"} {
		info, err := os.Stat(r.path(rel))
		r.check(err)
		r.write(rel, "XXXX")
		r.check(os.Chtimes(r.path(rel), info.ModTime(), info.ModTime()))
	}
	r.dav.onRequest(nil)
	r.mustSync()
	if got := r.dav.requests(); len(got) != 0 {
		t.Fatalf("files were read again: %v", got)
	}
}

func TestSettledConflictsLeaveTheList(t *testing.T) {
	r := newRig(t)
	for _, name := range []string{"deleted.txt", "excluded.txt", "open.txt"} {
		r.dav.put(name, "theirs")
		r.write(name, "mine")
	}
	r.mustSync()
	r.dav.rm("deleted.txt")
	r.check(os.Remove(r.path("deleted.txt")))
	r.check((Service{}).SaveExclusions(r.m.ID, "excluded.txt"))
	// A choice for a conflict that no longer exists must not stay behind.
	r.check((Service{}).ResolveConflicts(r.m.ID, []string{"deleted.txt"}, resolveKeepBoth))
	r.waitIdle()
	r.wantConflicts("open.txt: local file already exists")
	if left := pendingResolutions(r.m.ID); len(left) != 0 {
		t.Fatalf("choices left: %v", left)
	}
}

// The selection tree and the sync agree: only the unticked folder stops, whatever signs are in its name.
func TestFolderSelection(t *testing.T) {
	r := newRig(t)
	folders := []string{"2023", "photos", "photos/2023", "Trip [RAW]", "set[12]", "set1", "!inbox"}
	for _, folder := range folders {
		r.dav.put(folder+"/a.raw", "a")
	}
	r.mustSync()
	off := []string{"2023", "Trip [RAW]", "set[12]", "!inbox"}
	tick := func(ticked bool) {
		t.Helper()
		nodes, err := (Service{}).RemoteSubfolders(r.m.ID, "")
		r.check(err)
		for i := range nodes {
			nodes[i].Checked = ticked || !slices.Contains(off, nodes[i].Rel)
		}
		_, err = (Service{}).SaveFolderSelection(r.m.ID, nodes)
		r.check(err)
		again, err := (Service{}).RemoteSubfolders(r.m.ID, "")
		r.check(err)
		if !slices.Equal(again, nodes) {
			t.Fatalf("saved %+v\nshown %+v", nodes, again)
		}
	}
	tick(false)
	for _, folder := range folders {
		r.dav.put(folder+"/new.raw", "n")
	}
	r.mustSync()
	for _, folder := range folders {
		if got, want := r.read(folder+"/new.raw") == "n", !slices.Contains(off, folder); got != want {
			t.Errorf("%s: synced %v, want %v", folder, got, want)
		}
	}
	tick(true)
	r.mustSync()
	if r.tree() != r.dav.tree() {
		t.Fatalf("local  %q\nserver %q", r.tree(), r.dav.tree())
	}
}
