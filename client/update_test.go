package client

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNewerRelease(t *testing.T) {
	for tag, want := range map[string]bool{"v0.1.10": true, "1.0.0": true, "0.1.9": false, "0.1.8": false, "0.2.0-beta": false, "../1.0.0": false} {
		if newerRelease(tag, "v0.1.9") != want {
			t.Error(tag)
		}
	}
	if newerRelease("1.0.0", "dev") {
		t.Error("development build offered update")
	}
}

func TestUpdateAsset(t *testing.T) {
	home := t.TempDir()
	prefix := filepath.Join(home, ".local")
	linux := filepath.Join(prefix, "bin", "kaliumdrive")
	windows := filepath.Join(home, "kaliumdrive.exe")
	check := func(platform, arch, path, want string) {
		t.Helper()
		if got, _ := updateAsset(platform, arch, path, home); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
	check("linux", "amd64", linux, "kaliumdrive-linux-amd64.bin")
	// A standalone binary keeps its former file name through an update.
	check("linux", "amd64", filepath.Join(home, "custom"), "kaliumdrive-linux-amd64.bin")
	check("windows", "amd64", filepath.Join(home, "custom.exe"), "kaliumdrive-windows-amd64.zip")
	check("windows", "amd64", windows, "kaliumdrive-windows-amd64.zip")
	for _, file := range []string{filepath.Join(prefix, "share/doc/kaliumdrive/shell-install"), filepath.Join(home, "unins000.exe"), filepath.Join(home, "KaliumDrive-LICENSE.txt")} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	check("linux", "amd64", linux, "kaliumdrive-linux-install.sh")
	check("linux", "arm64", linux, "kaliumdrive-linux-install.sh")
	check("windows", "amd64", windows, "kaliumdrive-windows-amd64-setup.exe")
	check("darwin", "arm64", "/Applications/KaliumDrive.app/Contents/MacOS/kaliumdrive", "kaliumdrive-macos-universal.dmg")
	check("darwin", "amd64", "/tmp/kaliumdrive", "kaliumdrive-macos-universal.dmg")
}

func TestStageUpdate(t *testing.T) {
	dir := t.TempDir()
	asset := releaseAsset{Name: "test.exe", Size: 3, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("abc")))}
	for _, bad := range []string{"ab", "abd", "abcd"} {
		if _, err := stageUpdate(dir, strings.NewReader(bad), asset); err == nil {
			t.Fatal(bad)
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	path, err := stageUpdate(dir, strings.NewReader("abc"), asset)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "abc" {
		t.Fatal(data, err)
	}
}

// updateServer serves a fake release list and downloads over TLS, and points
// the updater at it.
func updateServer(t *testing.T, tag, asset string, content []byte, digest string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"tag_name":%q,"assets":[{"name":%q,"size":%d,"digest":%q}]}`, tag, asset, len(content), digest)
	})
	mux.HandleFunc("/download/", func(w http.ResponseWriter, r *http.Request) { w.Write(content) })
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	oldClient, oldAPI, oldBase, oldVersion := updateClient, releaseAPI, downloadBase, version
	t.Cleanup(func() { updateClient, releaseAPI, downloadBase, version = oldClient, oldAPI, oldBase, oldVersion })
	updateClient, releaseAPI, downloadBase, version = server.Client(), server.URL+"/latest", server.URL+"/download/", "0.0.1"
}

func TestFindUpdate(t *testing.T) {
	content := []byte("new binary")
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(content))
	updateServer(t, "0.0.2", "kaliumdrive-test", content, digest)
	release, asset, err := findUpdate(context.Background(), "kaliumdrive-test")
	if err != nil || release.Tag != "0.0.2" || asset.Digest != digest {
		t.Fatalf("newer release: %+v %+v %v", release, asset, err)
	}
	if _, _, err := findUpdate(context.Background(), "kaliumdrive-other"); !errors.Is(err, errNoAsset) {
		t.Fatalf("asset for another build: %v", err)
	}
	version = "0.0.2"
	if _, _, err := findUpdate(context.Background(), "kaliumdrive-test"); !errors.Is(err, errUpToDate) {
		t.Fatalf("same version: %v", err)
	}
	updateServer(t, "0.0.2", "kaliumdrive-test", content, "")
	if _, _, err := findUpdate(context.Background(), "kaliumdrive-test"); !errors.Is(err, errNoAsset) {
		t.Fatalf("asset without a digest: %v", err)
	}
}

func TestInstallUpdateReplacesStandaloneBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows renames the running executable instead")
	}
	content := []byte("new binary")
	good := fmt.Sprintf("sha256:%x", sha256.Sum256(content))
	exe := filepath.Join(t.TempDir(), "kaliumdrive")
	if err := os.WriteFile(exe, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A download that does not match its digest leaves the executable alone.
	updateServer(t, "0.0.2", "kaliumdrive-test", content, good)
	bad := releaseAsset{Name: "kaliumdrive-test", Size: int64(len(content)), Digest: "sha256:" + strings.Repeat("0", 64)}
	if _, err := installUpdate(context.Background(), "0.0.2", bad, exe, "standalone binary"); err == nil {
		t.Fatal("installed a download with the wrong digest")
	}
	if got, _ := os.ReadFile(exe); string(got) != "old binary" {
		t.Fatalf("executable changed to %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".kaliumdrive-*")); len(left) != 0 {
		t.Fatalf("staged files left behind: %v", left)
	}
	asset := releaseAsset{Name: "kaliumdrive-test", Size: int64(len(content)), Digest: good}
	if _, err := installUpdate(context.Background(), "0.0.2", asset, exe, "standalone binary"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "new binary" {
		t.Fatalf("executable is %q", got)
	}
}
