package client

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMigrateAutostart(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	path := filepath.Join(base, "autostart", oldBinary+".desktop")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, disabled := range []bool{false, true} {
		data := "Exec=/usr/bin/gofileserver-sync --mygo-opened-at-login\n"
		if disabled {
			data += "Hidden=true\n"
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		calls := 0
		enable := func() error { calls++; return nil }
		if !disabled && replaceLogin(func() error { return errors.New("failed") }) == nil {
			t.Fatal("lost startup entry")
		}
		if err := replaceLogin(enable); err != nil {
			t.Fatal(err)
		}
		if (calls == 1) == disabled {
			t.Fatal("wrong sign-in preference")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("old entry remains")
		}
	}
}
