package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gofileserverclient/exclusions"
	"gofileserverclient/storage"
)

// removing has the IDs of folders that are being removed or are gone: nothing starts a sync or a watcher
// for them. An ID is never used again, so a removed one stays.
var removing sync.Map

// removeLockWait is how long a removal waits for a folder that is in use. A variable so tests can shorten it.
var removeLockWait = 10 * time.Second

// lockStopped waits for a stopped run to end and takes the locks of its folder.
func lockStopped(id string) (func(), error) {
	for deadline := time.Now().Add(removeLockWait); ; time.Sleep(20 * time.Millisecond) {
		desktop.Lock()
		running := desktop.running[id] != nil // it still writes its status after it released the locks
		desktop.Unlock()
		err := errSyncRunning
		if !running {
			var unlock func()
			if unlock, err = tryLockMapping(id); err == nil {
				return unlock, nil
			}
		}
		if !errors.Is(err, errSyncRunning) && !errors.Is(err, errMappingBusy) || time.Now().After(deadline) {
			return nil, err
		}
	}
}

// RemoveMapping forgets a sync folder. Remote files stay on the server, and the mapping
// database stays on disk, as with account removal. trashLocal moves the local folder to the trash.
func (Service) RemoveMapping(id string, trashLocal bool) error {
	if id == "" {
		return errors.New("mapping ID required")
	}
	ctx := context.Background()
	ms, err := readMappings(ctx, id)
	if err != nil {
		return err
	}
	if len(ms) != 1 {
		return errors.New("sync folder not found")
	}
	if _, busy := removing.LoadOrStore(id, true); busy {
		return errors.New("sync folder is already being removed")
	}
	removed := false
	defer func() {
		if !removed {
			removing.Delete(id)
			watchMappingByID(id)
		}
	}()
	// In this order: a run that ends before it is stopped can still plan a retry.
	stopRunning(id)
	stopWatch(id)
	unlock, err := lockStopped(id)
	if err != nil {
		return err
	}
	defer unlock()
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	res, err := db.ExecContext(ctx, "DELETE FROM mappings WHERE id=?", id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n != 1 {
		return errors.New("sync folder not found")
	}
	removed = true
	desktop.Lock()
	delete(desktop.status, id)
	desktop.Unlock()
	resolutionsMu.Lock()
	delete(resolutions, id)
	resolutionsMu.Unlock()
	emitSyncUpdate(SyncUpdate{id, "removed", "Sync folder removed"})
	if trashLocal {
		return trashRemovedFolders(ctx, []string{ms[0].Local}, "")
	}
	return nil
}

// RemoveAccount removes an account and its sync folders. trashLocal applies to all of them.
func (Service) RemoveAccount(id string, trashLocal bool) error {
	ctx := context.Background()
	var locals []string
	if trashLocal {
		var err error
		if locals, err = accountLocals(ctx, id); err != nil {
			return err
		}
	}
	if err := removeAccount(ctx, id); err != nil {
		return err
	}
	return trashRemovedFolders(ctx, locals, "")
}

func accountLocals(ctx context.Context, accountID string) ([]string, error) {
	if accountID == "" {
		return nil, errors.New("account ID required")
	}
	db, err := openDB(ctx)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := storage.QueryRows(ctx, db, "SELECT local FROM mappings WHERE account_id=?", accountID)
	if err != nil {
		return nil, err
	}
	var locals []string
	for _, row := range rows {
		locals = append(locals, row[0].(string))
	}
	return locals, nil
}

// TrashExcludedFolders moves unselected local folders of a sync folder to the trash.
// rels are relative to the sync folder's local root.
func (Service) TrashExcludedFolders(mappingID string, rels []string) error {
	ctx := context.Background()
	ms, err := readMappings(ctx, mappingID)
	if err != nil {
		return err
	}
	if len(ms) == 0 {
		return errors.New("sync folder not found")
	}
	if err := ms[0].historyErr(); err != nil {
		return err
	}
	global, err := (Service{}).GlobalExclusions()
	if err != nil {
		return err
	}
	rules := append(strings.Split(global, "\n"), ms[0].Exclusions...)
	var paths, purge []string
	for _, rel := range rels {
		rel = filepath.ToSlash(rel)
		if rel == "" || !filepath.IsLocal(filepath.FromSlash(rel)) {
			return errors.New("invalid folder path " + rel)
		}
		p := filepath.Join(ms[0].Local, filepath.FromSlash(rel))
		if !within(ms[0].Local, p) || hasSymlinkComponent(ms[0].Local, rel) {
			return errors.New("folder path crosses a symbolic link: " + rel)
		}
		// Judge by the saved rules, not by what the caller believes: the folder must be excluded
		// and must not hold anything the rules re-include.
		if excluded, descend := exclusions.Match(rel, rules); !excluded || descend {
			continue
		}
		paths = append(paths, p)
		purge = append(purge, rel)
	}
	if len(paths) == 0 {
		return nil
	}
	// Serialize with sync, then forget the history of what is about to disappear. Otherwise
	// re-enabling the folder would read the missing local copies as deletions and delete the server copies.
	unlock, err := tryLockMapping(mappingID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := forgetHistory(ctx, mappingID, purge); err != nil {
		return err
	}
	return trashRemovedFolders(ctx, paths, mappingID)
}

// forgetHistory drops baseline, hash cache, folder and conflict rows for each folder and everything under it.
func forgetHistory(ctx context.Context, mappingID string, rels []string) error {
	db, err := openMappingDB(ctx, mappingID)
	if err != nil {
		return err
	}
	defer db.Close()
	var statements []storage.Statement
	for _, rel := range rels {
		prefix := rel + "/"
		for _, table := range []string{"baseline", "filestat", "folders", "conflicts", "conflict_versions"} {
			statements = append(statements, storage.Statement{
				SQL:  "DELETE FROM " + table + " WHERE mapping_id=? AND (path=? OR substr(path,1,?)=?)",
				Args: []any{mappingID, rel, len(prefix), prefix},
			})
		}
	}
	// Acknowledgements go with their messages.
	statements = append(statements, storage.Statement{
		SQL:  "DELETE FROM state WHERE substr(key,1,?)=? AND substr(key,?) NOT IN (SELECT path FROM conflicts WHERE mapping_id=?)",
		Args: []any{len(ackPrefix), ackPrefix, len(ackPrefix) + 1, mappingID},
	})
	return storage.Transaction(ctx, db, statements)
}

// unselectedLocal lists the top-most unselected folders that exist under local.
func unselectedLocal(local string, nodes []FolderNode) []string {
	var excluded []string
	for _, n := range nodes {
		if n.Checked {
			continue
		}
		if _, err := os.Stat(filepath.Join(local, n.Rel)); err == nil {
			excluded = append(excluded, n.Rel)
		}
	}
	var top []string
	for _, rel := range excluded {
		if slices.ContainsFunc(excluded, func(o string) bool { return strings.HasPrefix(rel, o+"/") }) {
			continue
		}
		// Trashing an ancestor would also trash a selected descendant. "docs" can be the selected folder "Docs" on this disk.
		if slices.ContainsFunc(nodes, func(n FolderNode) bool {
			return n.Checked && (strings.HasPrefix(n.Rel, rel+"/") || sameEntry(local, n.Rel, rel))
		}) {
			continue
		}
		top = append(top, rel)
	}
	return top
}

// trashRemovedFolders moves local folders to the trash. A folder that equals, contains,
// or sits inside another sync folder's local root (skipID excluded) is kept.
func trashRemovedFolders(ctx context.Context, removed []string, skipID string) error {
	if len(removed) == 0 {
		return nil
	}
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := storage.QueryRows(ctx, db, "SELECT local FROM mappings WHERE id<>?", skipID)
	if err != nil {
		return err
	}
	var remaining []string
	for _, row := range rows {
		remaining = append(remaining, filepath.Clean(row[0].(string)))
	}
	var folders []string
	for _, folder := range removed {
		folder = filepath.Clean(folder)
		if overlapsAny(folder, remaining) {
			continue
		}
		if _, err := os.Stat(folder); errors.Is(err, os.ErrNotExist) {
			continue
		}
		folders = append(folders, folder)
	}
	// Trashing can take long on large trees; report the result as a sync update instead of blocking the UI.
	go func() {
		var failed []string
		for _, folder := range folders {
			if err := trashItem(folder); err != nil {
				failed = append(failed, folder+": "+err.Error())
			}
		}
		if len(failed) > 0 {
			emitSyncUpdate(SyncUpdate{skipID, "error", "Local folder could not be moved to trash: " + strings.Join(failed, "; ")})
			return
		}
		emitSyncUpdate(SyncUpdate{skipID, "trashed", fmt.Sprintf("Moved %d local folder(s) to trash", len(folders))})
	}()
	return nil
}

func overlapsAny(folder string, others []string) bool {
	return slices.ContainsFunc(others, func(other string) bool { return contains(folder, other) || contains(other, folder) })
}

// contains reports whether p is root or lies in it. A disk that ignores case has one folder for two spellings of its path.
func contains(root, p string) bool {
	for foldName(p) != foldName(root) {
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
	x, errX := os.Stat(root)
	y, errY := os.Stat(p)
	return p == root || (errX == nil && errY == nil && os.SameFile(x, y))
}
