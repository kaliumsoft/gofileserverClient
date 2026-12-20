package main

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
		rows, err := queryRows(ctx, db, "SELECT etag,hash FROM conflict_versions WHERE mapping_id=? AND path=?", mappingID, p)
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

// applyResolution performs one chosen decision for a path that still exists on the server.
// It returns the new baseline, or nil when the path has no baseline afterwards.
// Callers have already verified the path is inside the sync folder.
func applyResolution(ctx context.Context, db *sql.DB, c *http.Client, a Account, pwd []byte, mappingID, rel string,
	r remoteFile, p string, localExists bool, d decision, options syncOptions) (*baselineEntry, bool, error) {
	action := d.action
	recordAgain := func(reason string) (*baselineEntry, bool, error) {
		if err := recordConflictAt(ctx, db, mappingID, rel, reason, r.ETag, p); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	if ok, err := d.matchesReview(ctx, r.ETag, p); err != nil {
		return nil, false, err
	} else if !ok {
		return recordAgain("changed since you reviewed it; review again")
	}
	before, err := snapOf(p)
	if err != nil {
		return nil, false, err
	}
	switch {
	case action == resolveKeepLocal && !localExists:
		// Local copy is gone: keeping local means removing the server copy.
		options.logf("resolve %s: delete remote", rel)
		if err := deleteRemote(ctx, c, a, pwd, r.URL, r.ETag); err != nil {
			if errors.Is(err, errPrecondition) {
				return recordAgain("remote changed during resolution")
			}
			return nil, false, err
		}
		if err := deleteBaseline(ctx, db, mappingID, rel); err != nil {
			return nil, false, err
		}
		if err := clearConflict(ctx, db, mappingID, rel); err != nil {
			return nil, false, err
		}
		return nil, true, nil

	case action == resolveKeepLocal:
		info, err := os.Lstat(p)
		if err != nil {
			return nil, false, err
		}
		options.logf("resolve %s: upload local", rel)
		etag, h, err := upload(ctx, c, a, pwd, r.URL, p, r.ETag, options.transfer("Uploading", rel, 1, 1, info.Size()))
		if err != nil {
			if errors.Is(err, errPrecondition) {
				return recordAgain("remote changed during resolution")
			}
			return nil, false, err
		}
		if err := saveBaseline(ctx, db, mappingID, rel, etag, h); err != nil {
			return nil, false, err
		}
		if err := clearConflict(ctx, db, mappingID, rel); err != nil {
			return nil, false, err
		}
		return &baselineEntry{rel, etag, h}, false, nil

	case action == resolveKeepBoth && localExists:
		// Download first. The local file is only moved aside once the remote copy is on disk,
		// so a failed download never leaves the path empty. The incoming file gets a unique name,
		// so it can never replace a sibling.
		incomingFile, err := os.CreateTemp(filepath.Dir(p), tempPrefix+"incoming-*")
		if err != nil {
			return nil, false, err
		}
		incoming := incomingFile.Name()
		incomingFile.Close()
		defer os.Remove(incoming)
		options.logf("resolve %s: download remote", rel)
		if _, err := download(ctx, c, a, pwd, r.URL, incoming, r.ETag, nil, options.transfer("Downloading", rel, 1, 1, -1)); err != nil {
			if errors.Is(err, errPrecondition) {
				return recordAgain("remote changed during resolution")
			}
			return nil, false, err
		}
		if now, err := snapOf(p); err != nil {
			return nil, false, err
		} else if now != before {
			return recordAgain("local file changed during resolution")
		}
		copyPath, err := conflictCopyPath(p)
		if err != nil {
			return nil, false, err
		}
		options.logf("resolve %s: keep local as %s", rel, filepath.Base(copyPath))
		if err := os.Rename(p, copyPath); err != nil {
			_ = os.Remove(copyPath)
			return nil, false, err
		}
		if err := os.Rename(incoming, p); err != nil {
			if rerr := os.Rename(copyPath, p); rerr != nil {
				return nil, false, fmt.Errorf("keep both failed (%v) and local file could not be restored from %s: %w", err, copyPath, rerr)
			}
			return nil, false, err
		}
		return baselineAfterDownload(ctx, db, mappingID, rel, p, r)

	default:
		// keep-remote.
		options.logf("resolve %s: download remote", rel)
		if _, err := download(ctx, c, a, pwd, r.URL, p, r.ETag, &before, options.transfer("Downloading", rel, 1, 1, -1)); err != nil {
			if errors.Is(err, errLocalChanged) {
				return recordAgain("local file changed during resolution")
			}
			if errors.Is(err, errPrecondition) {
				return recordAgain("remote changed during resolution")
			}
			return nil, false, err
		}
		return baselineAfterDownload(ctx, db, mappingID, rel, p, r)
	}
}

// baselineAfterDownload records the downloaded file as the new baseline and clears its conflict.
func baselineAfterDownload(ctx context.Context, db *sql.DB, mappingID, rel, p string, r remoteFile) (*baselineEntry, bool, error) {
	h, err := fileHash(ctx, p)
	if err != nil {
		return nil, false, err
	}
	if err := saveBaseline(ctx, db, mappingID, rel, r.ETag, h); err != nil {
		return nil, false, err
	}
	if err := clearConflict(ctx, db, mappingID, rel); err != nil {
		return nil, false, err
	}
	return &baselineEntry{rel, r.ETag, h}, false, nil
}
