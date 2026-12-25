package client

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"gofileserverclient/storage"
)

// Conflict decisions chosen in the desktop app, applied by the next sync of the mapping.
// Key: mapping ID -> relative path -> action.
var (
	resolutionsMu sync.Mutex
	resolutions   = map[string]map[string]decision{}
)

// decision is a chosen action plus the versions the user reviewed. The sync applies it only
// while the server ETag and the local hash still match, so a decision can never act on newer work.
type decision struct {
	action string
	etag   string
	hash   string
}

const (
	resolveKeepLocal  = "keep-local"
	resolveKeepRemote = "keep-remote"
	resolveKeepBoth   = "keep-both"
)

// ResolveConflicts records a decision for each path and queues a sync of the mapping.
// Decisions stay pending until the sync applies them, so a failed run keeps them.
func (Service) ResolveConflicts(mappingID string, paths []string, action string) error {
	if mappingID == "" || len(paths) == 0 {
		return errors.New("mapping ID and conflict paths required")
	}
	if action != resolveKeepLocal && action != resolveKeepRemote && action != resolveKeepBoth {
		return fmt.Errorf("unknown conflict action %q", action)
	}
	ctx := context.Background()
	db, err := openMappingDB(ctx, mappingID)
	if err != nil {
		return err
	}
	defer db.Close()
	decided := make(map[string]decision, len(paths))
	for _, p := range paths {
		if p == "" {
			return errors.New("empty conflict path")
		}
		rows, err := storage.QueryRows(ctx, db, "SELECT etag,hash FROM conflict_versions WHERE mapping_id=? AND path=?", mappingID, p)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return fmt.Errorf("no reviewed conflict for %q; sync again to refresh it", p)
		}
		decided[p] = decision{action, rows[0][0].(string), rows[0][1].(string)}
	}
	resolutionsMu.Lock()
	if resolutions[mappingID] == nil {
		resolutions[mappingID] = map[string]decision{}
	}
	for p, d := range decided {
		resolutions[mappingID][p] = d
	}
	resolutionsMu.Unlock()
	_, err = desktop.enqueue(ctx, mappingID)
	return err
}

// PendingResolutions returns the chosen action of each path that no sync has applied yet.
func (Service) PendingResolutions(mappingID string) map[string]string {
	decided := pendingResolutions(mappingID)
	out := make(map[string]string, len(decided))
	for p, d := range decided {
		out[p] = d.action
	}
	return out
}

// ackPrefix starts the key in a mapping's state table that holds the acknowledged reason of one path.
const ackPrefix = "ack:"

// AcknowledgeProblems hides the "not synced" messages of these paths for as long as their text is reason.
// The next sync still tries the paths again.
func (Service) AcknowledgeProblems(mappingID string, paths []string, reason string) error {
	if mappingID == "" || len(paths) == 0 {
		return errors.New("mapping ID and paths required")
	}
	// A conflict needs a decision, so it cannot be hidden.
	if !strings.HasPrefix(reason, notSyncedPrefix) {
		return errors.New("only paths that could not be synced can be acknowledged")
	}
	ctx := context.Background()
	db, err := openMappingDB(ctx, mappingID)
	if err != nil {
		return err
	}
	defer db.Close()
	statements := make([]storage.Statement, 0, len(paths))
	for _, p := range paths {
		statements = append(statements, storage.Statement{
			SQL:  "INSERT OR REPLACE INTO state(key,value) SELECT ?,reason FROM conflicts WHERE mapping_id=? AND path=? AND reason=?",
			Args: []any{ackPrefix + p, mappingID, p, reason},
		})
	}
	return storage.Transaction(ctx, db, statements)
}

func pendingResolutions(mappingID string) map[string]decision {
	resolutionsMu.Lock()
	defer resolutionsMu.Unlock()
	out := make(map[string]decision, len(resolutions[mappingID]))
	for k, v := range resolutions[mappingID] {
		out[k] = v
	}
	return out
}

func forgetResolution(mappingID, rel string) {
	resolutionsMu.Lock()
	defer resolutionsMu.Unlock()
	delete(resolutions[mappingID], rel)
}

// matchesReview reports whether the server and local versions still equal the reviewed ones.
func (d decision) matchesReview(ctx context.Context, remoteETag, localPath string) (bool, error) {
	if remoteETag != d.etag {
		return false, nil
	}
	hash := ""
	if info, err := os.Lstat(localPath); err == nil && info.Mode().IsRegular() {
		if hash, err = fileHash(ctx, localPath); err != nil {
			return false, err
		}
	}
	return hash == d.hash, nil
}

// conflictCopyPath reserves an unused sibling name, e.g. "a (local copy).jpg", by creating it
// exclusively. Any error other than "exists" (such as a name too long) is returned at once.
// The caller renames over the reserved empty file.
func conflictCopyPath(p string) (string, error) {
	dir, name := filepath.Split(p)
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	candidate := filepath.Join(dir, stem+" (local copy)"+ext)
	for i := 2; i < 10000; i++ {
		f, err := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			return candidate, f.Close()
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		candidate = filepath.Join(dir, fmt.Sprintf("%s (local copy %d)%s", stem, i, ext))
	}
	return "", errors.New("no free conflict copy name")
}

// errReviewOutdated means the path changed on one side after the user chose.
var errReviewOutdated = errors.New("changed since you reviewed it; review again")

// applyResolution performs one chosen decision for a path that still exists on the server.
// An error means the choice was not applied. The server still has its version, and the local one is in place or in the trash.
// Callers have already verified the path is inside the sync folder.
func applyResolution(ctx context.Context, db *sql.DB, c *http.Client, a Account, pwd []byte, mappingID, rel string,
	r remoteFile, p string, d decision, options syncOptions) error {
	if ok, err := d.matchesReview(ctx, r.ETag, p); err != nil {
		return err
	} else if !ok {
		return errReviewOutdated
	}
	before, err := snapOf(p)
	if err != nil {
		return err
	}
	switch {
	case d.action == resolveKeepLocal && !before.exists:
		// Local copy is gone: keeping local means removing the server copy.
		options.logf("resolve %s: delete remote", rel)
		if err := deleteRemote(ctx, c, a, pwd, r.URL, r.ETag); err != nil {
			return err
		}
		return deleteBaseline(ctx, db, mappingID, rel)

	case d.action == resolveKeepLocal:
		options.logf("resolve %s: upload local", rel)
		etag, sent, err := upload(ctx, c, a, pwd, r.URL, p, r.ETag, d.hash, options.transfer("Uploading", rel, 1, 1, before.size))
		if err != nil {
			return err
		}
		return saveTransfer(ctx, db, mappingID, rel, etag, sent)

	case !before.exists:
		options.logf("resolve %s: download remote", rel)
		received, err := download(ctx, c, a, pwd, r.URL, p, r.ETag, &before, options.transfer("Downloading", rel, 1, 1, -1))
		if err != nil {
			return err
		}
		return saveTransfer(ctx, db, mappingID, rel, r.ETag, received)
	}
	// Keep both, or keep remote while there is a local version.
	// Download first. The local file is only moved aside once the remote copy is on disk,
	// so a failed download never leaves the path empty. The incoming file gets a unique name,
	// so it can never replace a sibling.
	incomingFile, err := os.CreateTemp(filepath.Dir(p), tempPrefix+"incoming-*")
	if err != nil {
		return err
	}
	incoming := incomingFile.Name()
	defer os.Remove(incoming)
	if err := incomingFile.Close(); err != nil {
		return fmt.Errorf("close temporary download file: %w", err)
	}
	options.logf("resolve %s: download remote", rel)
	received, err := download(ctx, c, a, pwd, r.URL, incoming, r.ETag, nil, options.transfer("Downloading", rel, 1, 1, -1))
	if err != nil {
		return err
	}
	if info, err := os.Stat(p); err == nil {
		_ = os.Chmod(incoming, info.Mode().Perm()) // like download: the replacement keeps the permissions
	}
	if now, err := snapOf(p); err != nil {
		return err
	} else if now != before {
		return errLocalChanged
	}
	if d.action == resolveKeepRemote {
		// The trash keeps the local version, so a wrong click can be undone.
		options.logf("resolve %s: move local to trash", rel)
		if err := trashItem(p); err != nil {
			// %v on purpose: with %w, reasonFor would show only the cause and drop this text.
			return fmt.Errorf("local file could not be moved to trash: %v", err)
		}
		if err := os.Rename(incoming, p); err != nil {
			return fmt.Errorf("replace local file with download: %w", err)
		}
		return saveTransfer(ctx, db, mappingID, rel, r.ETag, received)
	}
	copyPath, err := conflictCopyPath(p)
	if err != nil {
		return err
	}
	options.logf("resolve %s: keep local as %s", rel, filepath.Base(copyPath))
	if err := os.Rename(p, copyPath); err != nil {
		// Still the empty file reserved above: if removal fails, only that stays behind.
		_ = os.Remove(copyPath)
		return fmt.Errorf("move local file to conflict copy: %w", err)
	}
	if err := os.Rename(incoming, p); err != nil {
		if rerr := os.Rename(copyPath, p); rerr != nil {
			// %v on purpose: with %w, reasonFor would not say where the local file is now.
			return fmt.Errorf("keep both failed (%v) and local file could not be restored from %s: %v", err, copyPath, rerr)
		}
		return fmt.Errorf("keep both: put download in place, local file restored: %w", err)
	}
	return saveTransfer(ctx, db, mappingID, rel, r.ETag, received)
}
