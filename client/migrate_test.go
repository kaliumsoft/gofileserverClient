package client

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMoveProfile(t *testing.T) {
	for _, state := range []string{"missing", "empty", "occupied"} {
		t.Run(state, func(t *testing.T) {
			base := t.TempDir()
			old, next := filepath.Join(base, oldBinary), filepath.Join(base, appConfigName)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(os.MkdirAll(filepath.Join(old, "mappings"), 0700))
			must(os.WriteFile(filepath.Join(old, "settings.db"), []byte("old"), 0600))
			must(os.WriteFile(filepath.Join(old, "mappings", "a.sqlite3"), []byte("history"), 0600))
			if state != "missing" {
				must(os.Mkdir(next, 0700))
			}
			if state == "occupied" {
				must(os.WriteFile(filepath.Join(next, "settings.db"), []byte("new"), 0600))
			}
			must(moveProfile(old, next))
			must(moveProfile(old, next))
			read := func(dir, file, want string) {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(dir, file))
				must(err)
				if string(data) != want {
					t.Fatalf("%s: %q", file, data)
				}
			}
			if state == "occupied" {
				read(next, "settings.db", "new")
				read(old, "settings.db", "old")
				return
			}
			read(next, "settings.db", "old")
			read(next, "mappings/a.sqlite3", "history")
		})
	}
}
