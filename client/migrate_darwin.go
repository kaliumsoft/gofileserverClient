package client

import (
	"errors"
	"github.com/egoist/mygo"
	"os"
	"os/exec"
	"path/filepath"
)

func checkLegacyProcess() error {
	err := exec.Command("/usr/bin/pgrep", "-fx", ".*/GoFileServer Sync.app/Contents/MacOS/GoFileServer Sync( .*)?").Run()
	var status *exec.ExitError
	if errors.As(err, &status) && status.ExitCode() == 1 {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("quit GoFileServer Sync before migrating to KaliumDrive")
}

// SMAppService can only change its own bundle. Released builds predate
// login items, but a development build may have been registered.
func replaceLogin(enable func() error) error {
	dir, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		return err
	}
	marker := filepath.Join(dir, "login-migration")
	if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if !mygo.App.OpenAtLogin() {
		answer, err := mygo.Dialog.Message(mygo.MessageOptions{Title: "Start at sign-in", Message: "Start KaliumDrive when you sign in?", Detail: "If you enabled GoFileServer Sync, remove its old entry in System Settings → General → Login Items.", Buttons: []string{"Keep off", "Start at sign-in"}})
		if err != nil {
			return err
		}
		if answer.Button == 1 {
			if err := enable(); err != nil {
				return err
			}
		}
	}
	return os.Remove(marker)
}

func migrateWebView() error { return nil }
