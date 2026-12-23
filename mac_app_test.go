package main

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Temporary: one run of the packaged Mac app against the WebDAV server of the tests. Removed before the merge.
func TestPackagedMacApp(t *testing.T) {
	app, shots := os.Getenv("MAC_APP"), os.Getenv("MAC_SHOTS")
	if app == "" {
		t.Skip("no packaged app")
	}
	run := func(stdin, name string, args ...string) string {
		cmd := exec.Command(name, args...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		t.Logf("%s %q: %v\n%s", filepath.Base(name), args, err, out)
		return string(out)
	}
	dir := t.TempDir()
	conf, local := filepath.Join(dir, "config"), filepath.Join(dir, "local")
	if err := os.Mkdir(local, 0755); err != nil {
		t.Fatal(err)
	}
	cli := func(stdin string, args ...string) string {
		return run(stdin, filepath.Join(app, "Contents", "MacOS", "GoFileServer Sync"), append([]string{"--config", conf}, args...)...)
	}
	here := func() string {
		var out []string
		filepath.WalkDir(local, func(p string, d os.DirEntry, _ error) error {
			if rel, _ := filepath.Rel(local, p); !d.IsDir() {
				data, _ := os.ReadFile(p)
				out = append(out, rel+"="+string(data))
			}
			return nil
		})
		return strings.Join(out, " ")
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		start := time.Now()
		for time.Since(start) < time.Minute {
			if ok() {
				t.Logf("ok after %s: %s", time.Since(start).Round(100*time.Millisecond), what)
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Errorf("NOT OK: %s", what)
	}

	dav := &fakeDAV{nodes: map[string]*davNode{"": {dir: true, etag: `"0"`}}}
	srv := httptest.NewServer(dav)
	defer srv.Close()
	for p, data := range map[string]string{"Foo.txt": "precious", "gone.txt": "x", "keep.txt": "k", "Docs/in.txt": "d"} {
		dav.put(p, data)
	}
	cli("secret\n", "add-account", srv.URL, "test")
	id := regexp.MustCompile(`"id":\s*"([^"]+)"`).FindStringSubmatch(cli("", "accounts", "--json"))
	if id == nil {
		t.Fatal("no account")
	}
	defer cli("", "remove-account", id[1])
	cli("", "add-mapping", id[1], "s", local)
	cli("", "sync", "--verbose")
	waitFor("the command line downloads", func() bool { return here() == "Docs/in.txt=d Foo.txt=precious gone.txt=x keep.txt=k" })

	// Another computer changes only the case of two names, deletes a file and adds one. Then the app starts.
	for _, p := range []string{"Foo.txt", "Docs", "gone.txt"} {
		dav.rm(p)
	}
	dav.put("foo.txt", "precious")
	dav.put("docs/in.txt", "d")
	dav.put("new.txt", "n")
	run("", "open", "-n", app, "--args", "--config", conf)
	want := "Docs/in.txt=d Foo.txt=precious keep.txt=k new.txt=n"
	waitFor("the app syncs at its start", func() bool { return here() == want })
	run("", "screencapture", "-x", filepath.Join(shots, "window.png"))
	if err := os.WriteFile(filepath.Join(local, "typed.txt"), []byte("typed"), 0644); err != nil {
		t.Fatal(err)
	}
	waitFor("the app sees and uploads a new file", func() bool { return dav.read("typed.txt") == "typed" })
	time.Sleep(3 * time.Second)
	run("", "screencapture", "-x", filepath.Join(shots, "window2.png"))
	t.Logf("here %q\nserver %q", here(), dav.tree())
	if got := dav.tree(); got != "docs/ docs/in.txt foo.txt keep.txt new.txt typed.txt" {
		t.Errorf("NOT OK: server has %s", got)
	}
	cli("", "conflicts")
	home, _ := os.UserHomeDir()
	_, err := os.Stat(filepath.Join(home, ".Trash", "gone.txt"))
	t.Logf("gone.txt in the trash: %v", err)
	run("", "pgrep", "-fl", "GoFileServer Sync")
	run("", "osascript", "-e", `tell application "System Events" to get name of every window of process "GoFileServer Sync"`)
	run("", "pkill", "-f", "GoFileServer Sync.app")

	// The same app as a browser would leave it after a download.
	loaded := filepath.Join(dir, "GoFileServer Sync.app")
	run("", "cp", "-R", app, loaded)
	run("", "xattr", "-r", "-w", "com.apple.quarantine", "0083;"+"65000000"+";Safari;", loaded)
	run("", "spctl", "--assess", "-vv", loaded)
	open := exec.Command("open", loaded)
	if err := open.Start(); err != nil {
		t.Log(err)
	}
	time.Sleep(12 * time.Second)
	run("", "screencapture", "-x", filepath.Join(shots, "downloaded.png"))
}
