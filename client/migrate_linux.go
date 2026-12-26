package client

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

func checkLegacyProcess() error {
	paths, _ := filepath.Glob("/proc/[0-9]*/exe")
	for _, path := range paths {
		exe, _ := os.Readlink(path)
		if filepath.Base(strings.TrimSuffix(exe, " (deleted)")) == oldBinary {
			return errors.New("quit GoFileServer Sync before migrating to KaliumDrive")
		}
	}
	return nil
}

func replaceLogin(enable func() error) error {
	base, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	for _, id := range []string{oldBinary, oldID} {
		path := filepath.Join(base, "autostart", id+".desktop")
		entry, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		data := string(entry)
		if !strings.Contains(data, "--mygo-opened-at-login") || !strings.Contains(data, oldBinary) {
			continue
		}
		if !strings.Contains(data, "Hidden=true") && !strings.Contains(data, "X-GNOME-Autostart-enabled=false") {
			if err := enable(); err != nil {
				return err
			}
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

func migrateWebView() error { return nil }
