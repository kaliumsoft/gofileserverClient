package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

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
	stopRunning(id)
	if !mappingLock(id).TryLock() {
		return errors.New("sync or account change in progress, retry when finished")
	}
	defer mappingLock(id).Unlock()
	stopWatch(id)
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := transaction(ctx, db, []statement{{SQL: "DELETE FROM mappings WHERE id=?", Args: []any{id}}}); err != nil {
		return err
	}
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
	rows, err := queryRows(ctx, db, "SELECT local FROM mappings WHERE account_id=?", accountID)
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
	var paths []string
	for _, rel := range rels {
		if rel == "" || !filepath.IsLocal(rel) {
			return errors.New("invalid folder path " + rel)
		}
		paths = append(paths, filepath.Join(ms[0].Local, rel))
	}
	return trashRemovedFolders(ctx, paths, mappingID)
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
		if !slices.ContainsFunc(excluded, func(o string) bool { return strings.HasPrefix(rel, o+"/") }) {
			top = append(top, rel)
		}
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
	rows, err := queryRows(ctx, db, "SELECT local FROM mappings WHERE id<>?", skipID)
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
	for _, other := range others {
		if other == folder || strings.HasPrefix(other, folder+string(filepath.Separator)) || strings.HasPrefix(folder, other+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
