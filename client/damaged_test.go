package client

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo"
	"gofileserverclient/storage"
)

func TestDamagedFolderDatabaseBlocksOnlyItsFolder(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	other := t.TempDir()
	r.check(addMapping(ctx, r.a.ID, "other", other))
	ms, err := mappings(ctx)
	r.check(err)
	broken := ms[1]
	// An exclusion that the broken folder must not lose, and a file that must stay local.
	r.check((Service{}).SaveExclusions(broken.ID, "private.txt"))
	r.check(os.WriteFile(filepath.Join(other, "private.txt"), []byte("p"), 0644))

	data, err := mygo.App.Path(mygo.PathUserData)
	r.check(err)
	file := filepath.Join(data, "mappings", broken.ID+".sqlite3")
	good, err := os.ReadFile(file)
	r.check(err)
	os.Remove(file + "-wal")
	os.Remove(file + "-shm")
	r.check(os.WriteFile(file, []byte("this is not a database, only garbage that is long enough"), 0600))

	ms, err = mappings(ctx)
	r.check(err)
	if len(ms) != 2 || ms[0].Error != "" || ms[1].Error == "" || ms[1].Exclusions == nil {
		t.Fatalf("mappings: %+v", ms)
	}
	r.write("a.txt", "a")
	results, err := syncAllWithOptions(ctx, syncOptions{})
	r.check(err)
	if syncFailures(results) != 1 || results[1].Message != syncFailedPrefix+ms[1].Error {
		t.Fatalf("results: %+v", results)
	}
	desktop.Lock()
	clear(desktop.status)
	desktop.Unlock()
	_, err = desktop.enqueue(ctx, "")
	r.check(err)
	r.waitIdle()
	_, err = desktop.enqueue(ctx, broken.ID)
	r.check(err)
	if got := (Service{}).Queue().Jobs[broken.ID]; got.State != "error" || got.Message != ms[1].Error {
		t.Fatalf("status: %+v", got)
	}
	if got := r.dav.tree(); got != "a.txt" {
		t.Fatalf("server %q", got)
	}
	r.wantConflicts()
	if err := runCLI([]string{"conflicts"}); err == nil {
		t.Fatal("conflicts did not report the broken folder")
	}
	r.check(runCLI([]string{"mappings"}))
	_, errList := (Service{}).RemoteSubfolders(broken.ID, "")
	_, errSelect := (Service{}).SaveFolderSelection(broken.ID, nil)
	_, errEdit := saveMapping(ctx, broken.ID, r.a.ID, "moved", other)
	for name, err := range map[string]error{
		"edit":      errEdit,
		"list":      errList,
		"selection": errSelect,
		"trash":     (Service{}).TrashExcludedFolders(broken.ID, nil),
		"rules":     (Service{}).SaveExclusions(broken.ID, ""),
	} {
		if err == nil || err.Error() != ms[1].Error {
			t.Errorf("%s: %v", name, err)
		}
	}

	// The next read that works ends the error, with the exclusions as they were.
	os.Remove(file + "-wal")
	os.Remove(file + "-shm")
	r.check(os.WriteFile(file, good, 0600))
	ms, err = mappings(ctx)
	r.check(err)
	if ms[1].Error != "" || len(ms[1].Exclusions) != 1 {
		t.Fatalf("not recovered: %+v", ms[1])
	}
	_, err = desktop.enqueue(ctx, broken.ID)
	r.check(err)
	r.waitIdle()
	if got := (Service{}).Queue().Jobs[broken.ID]; got.State != "done" {
		t.Fatalf("status after recovery: %+v", got)
	}

	r.check((Service{}).RemoveMapping(broken.ID, false))
	if ms, err = mappings(ctx); err != nil || len(ms) != 1 {
		t.Fatal(ms, err)
	}
}

// Only the list of conflicts of one folder is damaged: the other folders are still listed.
func TestDamagedConflictListBlocksOnlyItsFolder(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.check(addMapping(ctx, r.a.ID, "other", t.TempDir()))
	ms, err := mappings(ctx)
	r.check(err)
	for i, m := range ms {
		db, err := openMappingDB(ctx, m.ID)
		r.check(err)
		if i == 0 {
			r.check(recordConflictAt(ctx, db, m.ID, "a.txt", "both sides changed", "", ""))
		} else {
			// A missing table is created again, one with other columns is not.
			r.check(storage.Transaction(ctx, db, []storage.Statement{{SQL: "DROP TABLE conflicts"}, {SQL: "CREATE TABLE conflicts(x TEXT)"}}))
		}
		r.check(db.Close())
	}
	cs, err := conflicts(ctx)
	r.check(err)
	if len(cs) != 2 || cs[0] != (Conflict{ms[0].ID, "a.txt", "both sides changed"}) || cs[1].MappingID != ms[1].ID || cs[1].Path != "." ||
		!strings.HasPrefix(cs[1].Reason, notSyncedPrefix+"the list of conflicts cannot be read: ") {
		t.Fatalf("conflicts %+v", cs)
	}
	// The command names the broken folder in its error, and still prints what the other folders have.
	out, in, err := os.Pipe()
	r.check(err)
	stdout := os.Stdout
	os.Stdout = in
	errCLI := runCLI([]string{"conflicts"})
	os.Stdout = stdout
	in.Close()
	printed, err := io.ReadAll(out)
	r.check(err)
	if errCLI == nil || !strings.Contains(errCLI.Error(), "conflicts of "+ms[1].RemoteLabel+" ("+ms[1].ID+") are not listed: the list of conflicts cannot be read: ") {
		t.Fatalf("conflicts command: %v", errCLI)
	}
	if string(printed) != "a.txt: both sides changed\n" {
		t.Fatalf("conflicts command printed %q", printed)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := conflicts(canceled); err == nil {
		t.Fatal("a canceled call returned a list")
	}
}
