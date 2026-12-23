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

// Temporary: one run of the packaged Windows program against the WebDAV server of the tests. Removed before the merge.
func TestPackagedApp(t *testing.T) {
	app, shots := os.Getenv("APP"), os.Getenv("SHOTS")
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
		return run(stdin, app, append([]string{"--config", conf}, args...)...)
	}
	here := func() string {
		var out []string
		filepath.WalkDir(local, func(p string, d os.DirEntry, _ error) error {
			if rel, _ := filepath.Rel(local, p); !d.IsDir() {
				data, _ := os.ReadFile(p)
				out = append(out, filepath.ToSlash(rel)+"="+string(data))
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
	gui := exec.Command(app, "--config", conf)
	if err := gui.Start(); err != nil {
		t.Fatal(err)
	}
	ps := func(script string) { run("", "powershell", "-NoProfile", "-Command", script) }
	shot := func(name string) {
		ps(`Add-Type -AssemblyName System.Windows.Forms,System.Drawing; $b=[System.Windows.Forms.Screen]::PrimaryScreen.Bounds; ` +
			`$i=New-Object System.Drawing.Bitmap $b.Width,$b.Height; [System.Drawing.Graphics]::FromImage($i).CopyFromScreen($b.Location,[System.Drawing.Point]::Empty,$b.Size); ` +
			`$i.Save('` + filepath.Join(shots, name) + `')`)
	}
	want := "Docs/in.txt=d Foo.txt=precious keep.txt=k new.txt=n"
	waitFor("the app syncs at its start", func() bool { return here() == want })
	shot("window.png")
	if err := os.WriteFile(filepath.Join(local, "typed.txt"), []byte("typed"), 0644); err != nil {
		t.Fatal(err)
	}
	waitFor("the app sees and uploads a new file", func() bool { return dav.read("typed.txt") == "typed" })
	time.Sleep(5 * time.Second)
	shot("window2.png")
	t.Logf("here %q\nserver %q", here(), dav.tree())
	if got := dav.tree(); got != "docs/ docs/in.txt foo.txt keep.txt new.txt typed.txt" {
		t.Errorf("NOT OK: server has %s", got)
	}
	cli("", "conflicts")
	ps(`(New-Object -ComObject Shell.Application).Namespace(10).Items() | ForEach-Object { 'recycle bin: ' + $_.Name }`)
	ps(`Get-Process | Where-Object MainWindowTitle | ForEach-Object { $_.ProcessName + ': ' + $_.MainWindowTitle }`)
	gui.Process.Kill()
	gui.Wait()

	// A second sync folder on another drive, with this program and with v0.1.0.
	wd, _ := os.Getwd()
	t.Logf("temp folder on %s, second folder on %s", filepath.VolumeName(local), filepath.VolumeName(wd))
	for _, name := range []string{app, os.Getenv("OLD")} {
		conf := filepath.Join(dir, "conf-"+filepath.Base(filepath.Dir(name)))
		run("secret\n", name, "--config", conf, "add-account", srv.URL, "test")
		id := regexp.MustCompile(`"id":\s*"([^"]+)"`).FindStringSubmatch(run("", name, "--config", conf, "accounts", "--json"))
		run("", name, "--config", conf, "add-mapping", id[1], "s", local)
		run("", name, "--config", conf, "add-mapping", id[1], "s2", filepath.Join(wd, "second"))
		run("", name, "--config", conf, "remove-account", id[1])
	}
}
