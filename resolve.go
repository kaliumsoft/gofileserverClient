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
	resolutions   = map[string]map[string]string{}
)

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
	resolutionsMu.Lock()
	if resolutions[mappingID] == nil {
		resolutions[mappingID] = map[string]string{}
	}
	for _, p := range paths {
		if p == "" {
			resolutionsMu.Unlock()
			return errors.New("empty conflict path")
		}
		resolutions[mappingID][p] = action
	}
	resolutionsMu.Unlock()
	_, err := desktop.enqueue(context.Background(), mappingID)
	return err
}

func pendingResolutions(mappingID string) map[string]string {
	resolutionsMu.Lock()
	defer resolutionsMu.Unlock()
	out := make(map[string]string, len(resolutions[mappingID]))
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

// conflictCopyPath returns an unused sibling name, e.g. "a (local copy).jpg".
func conflictCopyPath(p string) string {
	dir, name := filepath.Split(p)
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	candidate := filepath.Join(dir, stem+" (local copy)"+ext)
	for i := 2; ; i++ {
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
		candidate = filepath.Join(dir, fmt.Sprintf("%s (local copy %d)%s", stem, i, ext))
	}
}

// applyResolution performs one chosen decision for a path that still exists on the server.
// It returns the new baseline, or nil when the path has no baseline afterwards.
// Callers have already verified the path is inside the sync folder.
func applyResolution(ctx context.Context, db *sql.DB, c *http.Client, a Account, pwd []byte, mappingID, rel string,
	r remoteFile, p string, localExists bool, action string, options syncOptions) (*baselineEntry, bool, error) {
	recordAgain := func(reason string) (*baselineEntry, bool, error) {
		if err := recordConflict(ctx, db, mappingID, rel, reason); err != nil {
			return nil, false, err
		}
		return nil, false, nil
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
		if err := upload(ctx, c, a, pwd, r.URL, p, r.ETag, options.transfer("Uploading", rel, 1, 1, info.Size())); err != nil {
			if errors.Is(err, errPrecondition) {
				return recordAgain("remote changed during resolution")
			}
			return nil, false, err
		}
		h, err := fileHash(ctx, p)
		if err != nil {
			return nil, false, err
		}
		etag := r.ETag
		if resp, er := head(ctx, c, a, pwd, r.URL); er == nil && resp != "" {
			etag = resp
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
		// so a failed download never leaves the path empty.
		copyPath := conflictCopyPath(p)
		incoming := filepath.Join(filepath.Dir(p), ".gfsync-incoming-"+filepath.Base(p))
		options.logf("resolve %s: download remote", rel)
		if err := download(ctx, c, a, pwd, r.URL, incoming, r.ETag, options.transfer("Downloading", rel, 1, 1, -1)); err != nil {
			if errors.Is(err, errPrecondition) {
				return recordAgain("remote changed during resolution")
			}
			return nil, false, err
		}
		options.logf("resolve %s: keep local as %s", rel, filepath.Base(copyPath))
		if err := os.Rename(p, copyPath); err != nil {
			_ = os.Remove(incoming)
			return nil, false, err
		}
		if err := os.Rename(incoming, p); err != nil {
			if rerr := os.Rename(copyPath, p); rerr != nil {
				return nil, false, fmt.Errorf("keep both failed (%v) and local file could not be restored from %s: %w", err, copyPath, rerr)
			}
			_ = os.Remove(incoming)
			return nil, false, err
		}
		return baselineAfterDownload(ctx, db, mappingID, rel, p, r)

	default:
		// keep-remote.
		options.logf("resolve %s: download remote", rel)
		if err := download(ctx, c, a, pwd, r.URL, p, r.ETag, options.transfer("Downloading", rel, 1, 1, -1)); err != nil {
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
