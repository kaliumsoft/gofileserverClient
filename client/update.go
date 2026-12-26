package client

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
)

var downloadStatus = mygo.NewEvent[string]("update:download")

var stableTag = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func newerRelease(tag, current string) bool {
	next, old := stableTag.FindStringSubmatch(tag), stableTag.FindStringSubmatch(current)
	if next == nil || old == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		if len(next[i]) != len(old[i]) {
			return len(next[i]) > len(old[i])
		}
		if next[i] != old[i] {
			return next[i] > old[i]
		}
	}
	return false
}

func updateAsset(platform, arch, exe, home string) (string, string) {
	base := "kaliumdrive-" + platform + "-" + arch
	switch platform {
	case "darwin":
		return "kaliumdrive-macos-universal.dmg", "disk image"
	case "windows":
		if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "unins000.exe")); err == nil {
			return base + "-setup.exe", "Windows installer"
		}
		return base + ".zip", "portable archive"
	case "linux":
		if exe == "/usr/bin/kaliumdrive" {
			format, _ := os.ReadFile("/usr/share/doc/kaliumdrive/format")
			switch strings.TrimSpace(string(format)) {
			case "deb":
				return base + ".deb", "Debian package"
			case "rpm":
				return base + ".rpm", "RPM package"
			}
		}
		for _, prefix := range []string{"/usr/local", filepath.Join(home, ".local")} {
			if exe == filepath.Join(prefix, "bin", "kaliumdrive") {
				if _, err := os.Stat(filepath.Join(prefix, "share/doc/kaliumdrive/shell-install")); err == nil {
					if prefix == "/usr/local" {
						return "kaliumdrive-linux-install.sh", "system installer"
					}
					return "kaliumdrive-linux-install.sh", "user installer"
				}
			}
		}
	}
	return base + ".bin", "standalone binary"
}

type releaseAsset struct {
	Name, Digest string
	Size         int64
}
type githubRelease struct {
	Tag               string `json:"tag_name"`
	Draft, Prerelease bool
	Assets            []releaseAsset
}

var (
	releaseAPI   = "https://api.github.com/repos/kaliumsoft/KaliumDrive/releases/latest"
	downloadBase = "https://github.com/kaliumsoft/KaliumDrive/releases/download/"
	// updateClient is replaced in tests.
	updateClient = http.DefaultClient

	errUpToDate = errors.New("up to date")
	errNoAsset  = errors.New("no verified download for this build")

	// checking is set while an update check or install runs, so that the
	// startup check and the About button do not overlap.
	checking atomic.Bool
)

func getUpdate(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := updateClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Scheme != "https" {
		resp.Body.Close()
		return nil, fmt.Errorf("update request failed (%s)", resp.Status)
	}
	return resp.Body, nil
}

// findUpdate returns the latest release and its asset called name when it is
// newer than this build. errUpToDate means it is not; errNoAsset means it is
// but has no download with a SHA-256 digest for this build.
func findUpdate(ctx context.Context, name string) (githubRelease, releaseAsset, error) {
	lookup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	body, err := getUpdate(lookup, releaseAPI)
	if err != nil {
		return githubRelease{}, releaseAsset{}, err
	}
	var release githubRelease
	err = json.NewDecoder(io.LimitReader(body, 1<<20)).Decode(&release)
	body.Close()
	if err != nil {
		return githubRelease{}, releaseAsset{}, fmt.Errorf("read the update information: %w", err)
	}
	if release.Draft || release.Prerelease || !newerRelease(release.Tag, version) {
		return release, releaseAsset{}, errUpToDate
	}
	for _, asset := range release.Assets {
		if asset.Name == name && asset.Size > 0 && asset.Size <= 512<<20 && strings.HasPrefix(asset.Digest, "sha256:") {
			return release, asset, nil
		}
	}
	return release, releaseAsset{}, errNoAsset
}

// checkUpdate looks for a newer release and offers it. manual (the About
// button) also reports "up to date" and failures and ignores a skipped
// version; the startup check stays silent.
func checkUpdate(ctx context.Context, manual bool) {
	if !checking.CompareAndSwap(false, true) {
		return
	}
	defer checking.Store(false)
	say := func(msg string) {
		if manual {
			mygo.Dialog.Message(mygo.MessageOptions{Title: "KaliumDrive update", Message: msg})
		}
	}
	if !stableTag.MatchString(version) {
		say("Update checks need a release build (this is " + version + ").")
		return
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		say("Could not locate the KaliumDrive executable: " + err.Error())
		return
	}
	home, _ := os.UserHomeDir()
	name, kind := updateAsset(runtime.GOOS, runtime.GOARCH, exe, home)
	release, asset, err := findUpdate(ctx, name)
	switch {
	case errors.Is(err, errUpToDate):
		say("KaliumDrive " + version + " is up to date.")
		return
	case errors.Is(err, errNoAsset):
		say("KaliumDrive " + release.Tag + " is available, but has no verified download for this build.")
		return
	case err != nil:
		say("Could not check for updates: " + err.Error())
		return
	}
	dir, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		say(err.Error())
		return
	}
	skip := filepath.Join(dir, "skipped-update")
	if data, _ := os.ReadFile(skip); !manual && string(data) == release.Tag {
		return
	}
	detail := "Download and verify the " + kind + ", quit KaliumDrive and install? Restart KaliumDrive after installation."
	switch kind {
	case "standalone binary":
		detail = "Replace " + exe + "? Restart KaliumDrive when ready to use the update."
	case "disk image":
		detail = "Download and open the disk image? Quit KaliumDrive before dragging the app to Applications."
	case "Windows installer":
		detail = "Download and launch setup? Quit KaliumDrive before continuing in setup."
	case "portable archive":
		detail = "Download and open the portable ZIP? Quit KaliumDrive before extracting both programs."
	}
	answer, err := mygo.Dialog.Message(mygo.MessageOptions{Title: "KaliumDrive update", Message: "KaliumDrive " + release.Tag + " is available (current " + version + ").", Detail: detail, Buttons: []string{"Later", "Skip this version", "Update"}})
	if err != nil {
		return
	}
	switch answer.Button {
	case 1:
		if err := os.WriteFile(skip, []byte(release.Tag), 0600); err != nil {
			mygo.Dialog.Error("Cannot skip update", err.Error())
		}
		return
	case 2:
	default:
		return
	}
	_ = downloadStatus.Broadcast(release.Tag)
	defer downloadStatus.Broadcast("")
	msg, err := installUpdate(ctx, release.Tag, asset, exe, kind)
	if err != nil {
		mygo.Dialog.Error("KaliumDrive update failed", err.Error())
	} else if msg != "" {
		mygo.Dialog.Message(mygo.MessageOptions{Title: "KaliumDrive update", Message: msg})
	}
}

func (Service) CheckForUpdate() {
	checkUpdate(context.Background(), true)
}

func stageUpdate(dir string, src io.Reader, asset releaseAsset) (string, error) {
	file, err := os.CreateTemp(dir, ".kaliumdrive-*"+filepath.Ext(asset.Name))
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(src, asset.Size+1))
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil && (n != asset.Size || fmt.Sprintf("sha256:%x", hash.Sum(nil)) != asset.Digest) {
		err = fmt.Errorf("download verification failed for %s", asset.Name)
	}
	if err == nil {
		err = os.Chmod(file.Name(), 0755)
	}
	if err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

// Privileged installers run only a root-owned copy verified after elevation.
const rootInstall = `set -eu
dir=$(mktemp -d)
trap 'rm -rf -- "$dir"' EXIT
file="$dir/package.$3"
cat -- "$1" > "$file"
printf '%s  %s\n' "$2" "$file" | sha256sum -c - >/dev/null
case "$3" in
 sh) /bin/sh "$file" ;;
 deb) dpkg -i "$file" ;;
 rpm) rpm -U "$file" ;;
 *) exit 1 ;;
esac`

// A separate shell waits for the normal quit path to stop all syncs and
// release file locks before the package manager's running-process check.
const afterQuit = `set -eu
pid=$1
file=$2
shift 2
trap 'rm -f -- "$file"; rmdir -- "$(dirname "$file")"' EXIT
while kill -0 "$pid" 2>/dev/null; do sleep 0.2; done
if ! "$@"; then
 if command -v zenity >/dev/null; then zenity --error --text="KaliumDrive update failed. Install the package manually."; fi
 exit 1
fi`

func installUpdate(ctx context.Context, tag string, asset releaseAsset, exe, kind string) (string, error) {
	dir := filepath.Dir(exe)
	if kind != "standalone binary" {
		var err error
		dir, err = os.MkdirTemp("", "kaliumdrive-update-")
		if err != nil {
			return "", err
		}
		defer func() {
			if dir != "" {
				os.RemoveAll(dir)
			}
		}()
	}
	download, cancel := context.WithTimeout(ctx, 30*time.Minute) // for slow connections
	defer cancel()
	body, err := getUpdate(download, downloadBase+tag+"/"+asset.Name)
	if err != nil {
		return "", err
	}
	path, err := stageUpdate(dir, body, asset)
	body.Close()
	if err != nil {
		return "", err
	}
	defer func() {
		if path != "" {
			os.Remove(path)
		}
	}()
	var cmd *exec.Cmd
	switch kind {
	case "disk image":
		cmd = exec.Command("/usr/bin/hdiutil", "attach", "-autoopen", path)
	case "Windows installer":
		cmd = exec.Command(path)
	case "portable archive":
		cmd = exec.Command("explorer.exe", path)
		if err := cmd.Start(); err != nil {
			return "", err
		}
		msg := "Extract both programs from " + path + " after quitting KaliumDrive."
		path, dir = "", ""
		return msg, nil
	case "user installer", "system installer", "Debian package", "RPM package":
		args := []string{"-c", afterQuit, "sh", strconv.Itoa(os.Getpid()), path}
		if kind == "user installer" {
			args = append(args, "/bin/sh", path, "--user")
		} else {
			pkexec, err := exec.LookPath("pkexec")
			if err != nil {
				return "", errors.New("install polkit for system updates or update manually")
			}
			args = append(args, pkexec, "/bin/sh", "-c", rootInstall, "sh", path, strings.TrimPrefix(asset.Digest, "sha256:"), strings.TrimPrefix(filepath.Ext(asset.Name), "."))
		}
		cmd = exec.Command("/bin/sh", args...)
		if err := cmd.Start(); err != nil {
			return "", err
		}
		path, dir = "", ""
		mygo.App.Quit()
		return "", nil
	default:
		if err := os.Rename(path, exe); err != nil {
			return "", err
		}
		return "KaliumDrive " + tag + " installed. Restart when ready.", nil
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return "", nil
}
