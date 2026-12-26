package client

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/egoist/mygo"
)

const oldName = "GoFileServer Sync"
const oldBinary = "gofileserver-sync"
const oldID = "dev.bartsch.gofileserver-sync"

// Move the entire tree on one filesystem, including SQLite sidecars and locks.
// Never merge independent profiles or follow a redirected legacy directory.
func moveProfile(from, to string) error {
	info, err := os.Lstat(from)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("cannot migrate %s: expected a directory", from)
	}
	if info, err := os.Lstat(to); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("expected a directory at %s", to)
		}
		entries, err := os.ReadDir(to)
		if err != nil || len(entries) != 0 {
			return err
		}
		if err := os.Remove(to); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(from, to); err != nil {
		return fmt.Errorf("move %s to %s: %w", from, to, err)
	}
	return nil
}

func migrateProfile(base string) error {
	old := filepath.Join(base, oldBinary)
	if _, err := os.Lstat(old); err == nil {
		if err := checkLegacyProcess(); err != nil {
			return err
		}
	}
	if err := migrateWebView(); err != nil {
		return err
	}
	next := filepath.Join(base, appConfigName)
	_, before := os.Lstat(old)
	if err := moveProfile(old, next); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" && before == nil {
		if _, err := os.Lstat(old); errors.Is(err, os.ErrNotExist) {
			return os.WriteFile(filepath.Join(next, "login-migration"), nil, 0600)
		}
	}
	return nil
}

func migrateLogin() error {
	return replaceLogin(func() error { return mygo.App.SetOpenAtLogin(true) })
}
