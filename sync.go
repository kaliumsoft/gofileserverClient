package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

type davMulti struct {
	Responses []davResponse `xml:"response"`
}
type davResponse struct {
	Href   string        `xml:"href"`
	Status string        `xml:"status"`
	Props  []davPropstat `xml:"propstat"`
}
type davPropstat struct {
	Status string  `xml:"status"`
	Prop   davProp `xml:"prop"`
}

// statusOK reports whether a WebDAV status line such as "HTTP/1.1 200 OK" is a 2xx. An empty line counts as OK.
func statusOK(line string) bool {
	f := strings.Fields(line)
	if len(f) == 0 {
		return true
	}
	if len(f) < 2 {
		return false
	}
	code, err := strconv.Atoi(f[1])
	return err == nil && code >= 200 && code < 300
}

// prop returns the properties of the first successful propstat. ok is false when the server
// reported an error for this entry, or sent no properties: the listing is then not trustworthy.
func (r davResponse) prop() (davProp, bool) {
	if !statusOK(r.Status) {
		return davProp{}, false
	}
	for _, ps := range r.Props {
		if statusOK(ps.Status) {
			return ps.Prop, true
		}
	}
	return davProp{}, false
}

type davProp struct {
	ETag     string `xml:"getetag"`
	Resource struct {
		Collection *struct{} `xml:"collection"`
	} `xml:"resourcetype"`
}
type remoteFile struct {
	URL  string
	Rel  string
	ETag string
}

var davClient = &http.Client{
	Transport:     countingTransport{http.DefaultTransport},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var mappingLocks sync.Map

type syncOptions struct {
	mappingID string
	verbose   bool
	progress  bool
	output    io.Writer

	activity      func(string)
	missingAction string
}

func (o syncOptions) logf(format string, args ...any) {
	if o.verbose && o.output != nil {
		fmt.Fprintf(o.output, format+"\n", args...)
	}
}

func (o syncOptions) transfer(direction, rel string, index, count int, total int64) func(int64, int64, bool) {
	if o.activity == nil && (!o.progress || o.output == nil) {
		return nil
	}
	// Desktop shows: file name, then "Direction x of y at z/s", then "n of q files".
	label := fmt.Sprintf("%s %d of %d · %s", direction, index, count, rel)
	if o.activity != nil {
		o.activity(rel + "\n" + direction + " at 0 B/s\n" + fmt.Sprintf("%d of %d files", index, count))
	}
	start := time.Now()
	last := start
	return func(current, actualTotal int64, done bool) {
		now := time.Now()
		if !done && now.Sub(last) < 500*time.Millisecond {
			return
		}
		last = now
		if actualTotal > 0 {
			total = actualTotal
		}
		text := direction + " " + formatBytes(current)
		if total > 0 {
			text += " of " + formatBytes(total)
		}
		speed := "0 B/s"
		if elapsed := now.Sub(start); elapsed > 0 && current > 0 {
			speed = formatBytes(int64(float64(current)/elapsed.Seconds())) + "/s"
		}
		text += " at " + speed
		if o.activity != nil {
			o.activity(rel + "\n" + text + "\n" + fmt.Sprintf("%d of %d files", index, count))
		}
		if o.progress && o.output != nil {
			fmt.Fprint(o.output, "\r", label, " · ", text)
			if done {
				fmt.Fprintln(o.output)
			}
		}
	}
}

func listingProgress(found, previous int) string {
	if previous <= 0 || found > previous {
		return fmt.Sprintf("Listing remote files · %d found", found)
	}
	return fmt.Sprintf("Listing remote files · %d of ~%d (last scan)", found, previous)
}

type progressReader struct {
	r     io.Reader
	n     int64
	total int64
	cb    func(int64, int64, bool)
	touch func()
}

// stallTimeout cancels a transfer that moves no bytes for this long.
var stallTimeout = 2 * time.Minute

// errStalled marks a transfer cancelled by stallTimeout.
var errStalled = errors.New("transfer stalled")

// stallGuard returns a context that is cancelled after stallTimeout without progress.
// touch resets the timer; done releases it.
func stallGuard(parent context.Context) (ctx context.Context, touch func(), done func()) {
	ctx, cancel := context.WithCancel(parent)
	timer := time.AfterFunc(stallTimeout, cancel)
	return ctx, func() { timer.Reset(stallTimeout) }, func() { timer.Stop(); cancel() }
}

// stalled turns a cancellation caused by the stall timer into a readable error.
func stalled(err error, parent, guard context.Context) error {
	if err != nil && guard.Err() != nil && parent.Err() == nil {
		return fmt.Errorf("%w: no data for %s", errStalled, stallTimeout)
	}
	return err
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	if n > 0 && r.touch != nil {
		r.touch()
	}
	if n > 0 && r.cb != nil {
		r.cb(r.n, r.total, false)
	}
	return n, err
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for value := n / unit; value >= unit; value /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func emitSyncUpdate(update SyncUpdate) { _ = SyncUpdates.Broadcast(update) }

func syncAllWithOptions(ctx context.Context, options syncOptions) ([]SyncResult, error) {
	ms, e := readMappings(ctx, options.mappingID)
	if e != nil {
		return nil, e
	}
	if options.mappingID != "" && len(ms) == 0 {
		return nil, fmt.Errorf("unknown mapping %q", options.mappingID)
	}
	as, e := accounts(ctx)
	if e != nil {
		return nil, e
	}
	// Same rule as the desktop queue: one batch per server when parallel, else one batch in order.
	parallel, err := loadParallel()
	if err != nil {
		return nil, err
	}
	var batches [][]int
	if parallel {
		byAccount := map[string]int{}
		for i, m := range ms {
			b, ok := byAccount[m.AccountID]
			if !ok {
				b = len(batches)
				byAccount[m.AccountID] = b
				batches = append(batches, nil)
			}
			batches[b] = append(batches[b], i)
		}
	} else {
		all := make([]int, len(ms))
		for i := range ms {
			all[i] = i
		}
		batches = [][]int{all}
	}
	var board *statusBoard
	if options.progress && options.output != nil {
		board = newStatusBoard(options.output, ms)
		options.progress = false // the board replaces the per-transfer lines
	}
	out := make([]SyncResult, len(ms))
	errs := make([]error, len(batches))
	var wg sync.WaitGroup
	for b, idx := range batches {
		wg.Add(1)
		go func(b int, idx []int) {
			defer wg.Done()
			for _, i := range idx {
				r, err := syncOneMapping(ctx, ms[i], as, options, board)
				if err != nil {
					errs[b] = err
					return
				}
				out[i] = r
			}
		}(b, idx)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func syncOneMapping(ctx context.Context, m Mapping, as []Account, options syncOptions, board *statusBoard) (SyncResult, error) {
	options.logf("Syncing %s · %s", m.RemoteLabel, m.Local)
	if board != nil {
		board.set(m.ID, "syncing")
		options.activity = func(text string) { board.set(m.ID, text) }
	}
	if m.Paused {
		board.set(m.ID, "paused")
		return SyncResult{m.ID, "Paused"}, nil
	}
	var a *Account
	for i := range as {
		if as[i].ID == m.AccountID {
			a = &as[i]
			break
		}
	}
	if a == nil {
		return SyncResult{}, fmt.Errorf("mapping %s has no account", m.ID)
	}
	msg, err := syncWithRetry(ctx, m, *a, options, board)
	if err != nil {
		board.set(m.ID, "failed: "+err.Error())
		return SyncResult{m.ID, syncFailedPrefix + err.Error()}, nil
	}
	board.set(m.ID, "done: "+msg)
	return SyncResult{m.ID, msg}, nil
}

// CLI retry policy for a server that drops or restarts mid-sync: wait, double, give up after the budget.
// Finished files are kept in the baseline, so each attempt resumes where the last one stopped.
var (
	cliRetryBase   = 5 * time.Second
	cliRetryMax    = 2 * time.Minute
	cliRetryBudget = 30 * time.Minute
)

func syncWithRetry(ctx context.Context, m Mapping, a Account, options syncOptions, board *statusBoard) (string, error) {
	start := time.Now()
	delay := cliRetryBase
	for {
		msg, err := syncMappingWithOptions(ctx, m, a, options)
		if err == nil || !isConnectionLoss(err) || ctx.Err() != nil || time.Since(start)+delay > cliRetryBudget {
			return msg, err
		}
		text := fmt.Sprintf("server unavailable (%v); retrying in %s", err, delay)
		board.set(m.ID, text)
		if options.output != nil && board == nil {
			fmt.Fprintf(options.output, "%s: %s\n", m.RemoteLabel, text)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, cliRetryMax)
	}
}

// syncFailedPrefix marks a folder whose sync failed; the CLI exits non-zero when it sees one.
const syncFailedPrefix = "Sync failed: "

var errMissingLocal = errors.New("all previously synced files are missing locally; choose how to proceed in the desktop app")

// Check before any transfer. Downloading a new file first could hide an empty folder.
func missingLocal(ctx context.Context, local string, baseline map[string]baselineEntry, remote map[string]remoteFile) (bool, error) {
	missing := false
	for rel := range remote {
		if _, known := baseline[rel]; !known {
			continue
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		p := filepath.Join(local, filepath.FromSlash(rel))
		if !within(local, p) || hasSymlinkComponent(local, rel) {
			return false, fmt.Errorf("unsafe local path: %s", rel)
		}
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			missing = true
			continue
		}
		if err != nil {
			return false, err
		}
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("not a regular file: %s", rel)
		}
		return false, nil
	}
	return missing, nil
}

func syncMappingWithOptions(ctx context.Context, m Mapping, a Account, options syncOptions) (message string, syncErr error) {
	if m.Paused {
		return "Paused", nil
	}
	serverLock(a.Server).RLock()
	defer serverLock(a.Server).RUnlock()
	mu := mappingLock(m.ID)
	mu.Lock()
	defer mu.Unlock()
	unlockFile, lockErr := lockMappingFile(m.ID)
	if lockErr != nil {
		return "", lockErr
	}
	defer unlockFile()
	// A queued sync may still hold a mapping replaced by an edit.
	current, readErr := readMappings(ctx, m.ID)
	if readErr != nil {
		return "", readErr
	}
	if len(current) == 0 || current[0].Paused {
		return "Paused", nil
	}
	m = current[0]
	decisions := pendingResolutions(m.ID)
	global, errRules := (Service{}).GlobalExclusions()
	if errRules != nil {
		return "", errRules
	}
	rules := append(strings.Split(global, "\n"), m.Exclusions...)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	pwd, e := loadCredential(a.ID)
	if e != nil {
		return "", fmt.Errorf("load account credential: %w", e)
	}
	defer clear(pwd)
	client := davClient
	root := strings.TrimRight(m.Remote, "/") + "/"
	if options.activity != nil {
		options.activity("Connecting to " + a.Server + " (up to " + serverReachTimeout.String() + ")…")
	}
	if err := checkServer(ctx, a, pwd, root); err != nil {
		return "", err
	}
	if options.activity != nil {
		options.activity("Server reachable. Checking local folder " + m.Local + "…")
	}
	local := m.Local
	if e = os.MkdirAll(local, 0700); e != nil {
		return "", e
	}
	db, e := openMappingDB(ctx, m.ID)
	if e != nil {
		return "", e
	}
	defer db.Close()
	baseEntries, e := baselineEntries(ctx, db, m.ID)
	if e != nil {
		return "", e
	}
	baselineByPath := make(map[string]baselineEntry, len(baseEntries))
	for _, entry := range baseEntries {
		baselineByPath[entry.Path] = entry
	}
	if options.activity != nil {
		options.activity(fmt.Sprintf("Local folder ready. %d files in sync history. Listing remote files…", len(baseEntries)))
	}
	remote := map[string]remoteFile{}
	remoteDirs := map[string]bool{}
	// Every conflict in this run records the server and local versions it describes, so a later decision can be checked against them.
	recordConflict := func(ctx context.Context, db *sql.DB, id, rel, reason string) error {
		return recordConflictAt(ctx, db, id, rel, reason, remote[rel].ETag, filepath.Join(local, filepath.FromSlash(rel)))
	}
	scanned := 0
	foldersListed := 0
	previous := -1
	errCount := db.QueryRowContext(ctx, "SELECT value FROM state WHERE key='listed_files'").Scan(&previous)
	if errCount != nil && !errors.Is(errCount, sql.ErrNoRows) {
		return "", errCount
	}
	var lastList time.Time
	listing := func() {
		if time.Since(lastList) < 250*time.Millisecond {
			return
		}
		lastList = time.Now()
		text := fmt.Sprintf("%s · %d folders scanned", listingProgress(len(remote), previous), foldersListed)
		if options.activity != nil {
			options.activity(text)
		}
		if options.progress && options.output != nil {
			fmt.Fprintf(options.output, "\r%s · %s", m.RemoteLabel, text)
		}
	}
	queue := []string{root}

	for len(queue) > 0 {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		batch := queue[:min(len(queue), listWorkers)]
		queue = queue[len(batch):]
		listing()
		results, errs := propfindBatch(ctx, client, a, pwd, batch)
		foldersListed += len(batch)
		for i, current := range batch {
			if errs[i] != nil {
				return "", errs[i]
			}
			rows := results[i]
			sawSelf := false
			for _, r := range rows {
				scanned++
				if scanned%500 == 0 {
					listing()
				}
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				// A failed or empty entry means the listing is incomplete. Missing files would look deleted.
				prop, propOK := r.prop()
				if !propOK {
					return "", fmt.Errorf("incomplete listing of %s: no usable properties for %q (%s)", current, r.Href, strings.TrimSpace(r.Status))
				}
				ref, err := url.Parse(r.Href)
				if err != nil {
					return "", err
				}
				base, err := url.Parse(current)
				if err != nil {
					return "", err
				}
				href := base.ResolveReference(ref).String()
				if sameURL(href, current) {
					if prop.Resource.Collection == nil {
						return "", fmt.Errorf("remote path is no longer a folder: %s", current)
					}
					sawSelf = true
					continue
				}
				rel, err := relativeURL(root, href)
				if err != nil {
					return "", err
				}
				if isTempName(rel) {
					continue
				}
				excluded, descend := excludedPath(rel, rules)
				if prop.Resource.Collection != nil {
					if excluded && !descend {
						continue
					}
					remoteDirs[rel] = true
					queue = append(queue, ensureSlash(href))
				} else if !excluded {
					remote[rel] = remoteFile{href, rel, prop.ETag}
				}
			}
			if !sawSelf {
				return "", fmt.Errorf("incomplete listing of %s: server did not describe the folder itself", current)
			}
		}
	}
	if _, err := db.ExecContext(ctx, "INSERT OR REPLACE INTO state(key,value) VALUES('listed_files',?)", len(remote)); err != nil {
		return "", err
	}
	if options.progress && options.output != nil {
		fmt.Fprintf(options.output, "\r%s · Listed %d remote files\n", m.RemoteLabel, len(remote))
	}
	missing, err := missingLocal(ctx, local, baselineByPath, remote)
	if err != nil {
		return "", err
	}
	if missing && options.missingAction == "" {
		return "", errMissingLocal
	}
	if options.missingAction != "" && !missing {
		return "", errors.New("folder changed since the prompt; sync again to review")
	}
	if missing && options.missingAction == "download" {
		// Forget only the missing files being restored. A canceled restore must never
		// turn the remaining downloads into remote deletions on the next run.
		var reset []statement
		for rel := range remote {
			if _, known := baselineByPath[rel]; known {
				reset = append(reset, statement{SQL: "DELETE FROM baseline WHERE mapping_id=? AND path=?", Args: []any{m.ID, rel}})
				delete(baselineByPath, rel)
			}
		}
		if err := transaction(ctx, db, reset); err != nil {
			return "", err
		}
	} else if missing && options.missingAction != "remove" {
		return "", errMissingLocal
	}
	for rel := range remoteDirs {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if excluded, _ := excludedPath(rel, rules); excluded {
			continue
		}
		dir := filepath.Join(local, filepath.FromSlash(rel))
		if !within(local, dir) || hasSymlinkComponent(local, rel) {
			return "", fmt.Errorf("unsafe remote directory path: %q", rel)
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			return "", err
		}
	}
	downloaded, uploaded, conflicted := 0, 0, 0
	checked := 0
	for rel, r := range remote {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		checked++
		if options.activity != nil {
			options.activity(rel + "\n" + fmt.Sprintf("Checking remote file %d of %d", checked, len(remote)))
		}
		p := filepath.Join(local, filepath.FromSlash(rel))
		if !within(local, p) || hasSymlinkComponent(local, rel) {
			return "", fmt.Errorf("remote path escapes sync folder: %q", rel)
		}
		old := baselineByPath[rel]
		oldETag, oldHash := old.ETag, old.Hash
		info, statErr := os.Lstat(p)
		exists := statErr == nil
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return "", statErr
		}
		before := fileSnap{}
		if exists {
			before = fileSnap{true, info.Size(), info.ModTime().UnixNano()}
		}
		if exists && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing symbolic link: %s", rel)
		}
		if action, ok := decisions[rel]; ok {
			entry, deleted, e := applyResolution(ctx, db, client, a, pwd, m.ID, rel, r, p, exists, action, options)
			if e != nil {
				return "", e
			}
			if entry != nil {
				baselineByPath[rel] = *entry
			} else if deleted {
				delete(baselineByPath, rel)
			}
			forgetResolution(m.ID, rel)
			continue
		}
		if oldETag == "" {
			if exists {
				h, e := fileHash(ctx, p)
				if e != nil {
					return "", e
				}
				if h != oldHash && oldHash != "" {
					conflicted++
					options.logf("conflict %s: local and remote both changed", rel)
					if err := recordConflict(ctx, db, m.ID, rel, "local and remote both changed"); err != nil {
						return "", err
					}
					continue
				}
				if oldHash == "" {
					// Without history, compare bytes before adopting either copy.
					digest := sha256.New()
					err := fetchRemote(ctx, client, a, pwd, r.URL, r.ETag, digest, options.transfer("Comparing", rel, checked, len(remote), -1))
					if err != nil && !errors.Is(err, errPrecondition) {
						return "", err
					}
					if err == nil && h == hex.EncodeToString(digest.Sum(nil)) {
						if err = saveBaseline(ctx, db, m.ID, rel, r.ETag, h); err != nil {
							return "", err
						}
						if err := clearConflict(ctx, db, m.ID, rel); err != nil {
							return "", err
						}
						continue
					}
					conflicted++
					options.logf("conflict %s: local file already exists", rel)
					if err := recordConflict(ctx, db, m.ID, rel, "local file already exists"); err != nil {
						return "", err
					}
					continue
				}
			}
			options.logf("download %s", rel)
			h, e := download(ctx, client, a, pwd, r.URL, p, r.ETag, &before, options.transfer("Downloading", rel, checked, len(remote), -1))
			if errors.Is(e, errLocalChanged) {
				conflicted++
				if err := recordConflict(ctx, db, m.ID, rel, "local file changed while the remote version downloaded; both kept"); err != nil {
					return "", err
				}
				continue
			}
			if e != nil {
				return "", e
			}
			if e = saveBaseline(ctx, db, m.ID, rel, r.ETag, h); e != nil {
				return "", e
			}
			baselineByPath[rel] = baselineEntry{rel, r.ETag, h}
			if err := clearConflict(ctx, db, m.ID, rel); err != nil {
				return "", err
			}
			downloaded++
			continue
		}
		if !exists {
			if oldETag != "" && r.ETag == oldETag {
				options.logf("delete remote %s", rel)
				if e = deleteRemote(ctx, client, a, pwd, r.URL, oldETag); e == nil {
					if e = deleteBaseline(ctx, db, m.ID, rel); e != nil {
						return "", e
					}
					delete(baselineByPath, rel)
					if err := clearConflict(ctx, db, m.ID, rel); err != nil {
						return "", err
					}
					continue
				} else if !errors.Is(e, errPrecondition) {
					return "", e
				}
			}
			conflicted++
			options.logf("conflict %s: local deletion kept remote version", rel)
			if err := recordConflict(ctx, db, m.ID, rel, "local file was deleted after the remote version changed; remote file preserved"); err != nil {
				return "", err
			}
			continue
		}
		lh, e := cachedHash(ctx, db, m.ID, rel, p)
		if e != nil {
			return "", e
		}
		localChanged := lh != oldHash
		remoteChanged := r.ETag != oldETag
		if localChanged && remoteChanged {
			conflicted++
			options.logf("conflict %s: both sides changed", rel)
			if err := recordConflict(ctx, db, m.ID, rel, "both sides changed"); err != nil {
				return "", err
			}
			continue
		}
		if remoteChanged {
			options.logf("download %s", rel)
			h, e := download(ctx, client, a, pwd, r.URL, p, r.ETag, &before, options.transfer("Downloading", rel, checked, len(remote), -1))
			if e != nil {
				if errors.Is(e, errLocalChanged) {
					conflicted++
					if err := recordConflict(ctx, db, m.ID, rel, "local file changed while the remote version downloaded; both kept"); err != nil {
						return "", err
					}
					continue
				}
				if errors.Is(e, errPrecondition) {
					conflicted++
					options.logf("conflict %s: remote changed during download", rel)
					if err := recordConflict(ctx, db, m.ID, rel, "remote changed during download"); err != nil {
						return "", err
					}
					continue
				}
				return "", e
			}
			if e = saveBaseline(ctx, db, m.ID, rel, r.ETag, h); e != nil {
				return "", e
			}
			baselineByPath[rel] = baselineEntry{rel, r.ETag, h}
			downloaded++
		} else if localChanged {
			options.logf("upload %s", rel)
			etag, h, e := upload(ctx, client, a, pwd, r.URL, p, oldETag, options.transfer("Uploading", rel, checked, len(remote), info.Size()))
			if e != nil {
				if errors.Is(e, errPrecondition) {
					conflicted++
					options.logf("conflict %s: remote changed during upload", rel)
					if err := recordConflict(ctx, db, m.ID, rel, "remote changed during upload"); err != nil {
						return "", err
					}
					continue
				}
				return "", e
			}
			// h hashes the bytes sent, so an edit made during upload shows up as a local change next sync.
			if e = saveBaseline(ctx, db, m.ID, rel, etag, h); e != nil {
				return "", e
			}
			baselineByPath[rel] = baselineEntry{rel, etag, h}
			uploaded++
		}
		if err := clearConflict(ctx, db, m.ID, rel); err != nil {
			return "", err
		}
	}
	for index, base := range baseEntries {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if options.activity != nil {
			options.activity(fmt.Sprintf("Checking sync history · %d of %d", index+1, len(baseEntries)))
		}
		if excluded, _ := excludedPath(base.Path, rules); excluded {
			// Forget excluded files: if they return later with their local copy gone, old history would read as a deletion.
			if e = deleteBaseline(ctx, db, m.ID, base.Path); e != nil {
				return "", e
			}
			delete(baselineByPath, base.Path)
			continue
		}
		if _, ok := remote[base.Path]; ok {
			continue
		}
		p := filepath.Join(local, filepath.FromSlash(base.Path))
		// An ancestor symlink would redirect Lstat and trash outside the sync folder.
		if dir := path.Dir(base.Path); !within(local, p) || (dir != "." && hasSymlinkComponent(local, dir)) {
			options.logf("conflict %s: unsafe local path", base.Path)
			if err := recordConflict(ctx, db, m.ID, base.Path, "remote file was deleted; local path crosses a symbolic link, file preserved"); err != nil {
				return "", err
			}
			conflicted++
			continue
		}
		info, statErr := os.Lstat(p)
		if errors.Is(statErr, os.ErrNotExist) {
			if e = deleteBaseline(ctx, db, m.ID, base.Path); e != nil {
				return "", e
			}
			delete(baselineByPath, base.Path)
			if err := clearConflict(ctx, db, m.ID, base.Path); err != nil {
				return "", err
			}
			continue
		}
		if statErr != nil {
			return "", statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			options.logf("conflict %s: symbolic link preserved", base.Path)
			if err := recordConflict(ctx, db, m.ID, base.Path, "remote file was deleted; symbolic link preserved"); err != nil {
				return "", err
			}
			conflicted++
			continue
		}
		if d, ok := decisions[base.Path]; ok {
			forgetResolution(m.ID, base.Path)
			match, er := d.matchesReview(ctx, "", p)
			if er != nil {
				return "", er
			}
			if !match {
				if err := recordConflict(ctx, db, m.ID, base.Path, "changed since you reviewed it; review again"); err != nil {
					return "", err
				}
				conflicted++
				continue
			}
			if d.action == resolveKeepRemote {
				// The server deletion wins: trash the local copy.
				if er = trashItem(p); er != nil {
					if err := recordConflict(ctx, db, m.ID, base.Path, "local file could not be moved to trash: "+er.Error()); err != nil {
						return "", err
					}
					conflicted++
					continue
				}
				options.logf("move to trash %s", base.Path)
			} else {
				options.logf("resolve %s: upload local as new file", base.Path)
			}
			// Keep local and keep both forget the history; the upload pass sends the file as new.
			if er = deleteBaseline(ctx, db, m.ID, base.Path); er != nil {
				return "", er
			}
			delete(baselineByPath, base.Path)
			if err := clearConflict(ctx, db, m.ID, base.Path); err != nil {
				return "", err
			}
			continue
		}
		h, er := fileHash(ctx, p)
		if er != nil {
			return "", er
		}
		if h != base.Hash {
			options.logf("conflict %s: local changes preserved", base.Path)
			if err := recordConflict(ctx, db, m.ID, base.Path, "remote file was deleted; local changes preserved"); err != nil {
				return "", err
			}
			conflicted++
			continue
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if er = trashItem(p); er != nil {
			if err := recordConflict(ctx, db, m.ID, base.Path, "remote file was deleted; local file could not be moved to trash: "+er.Error()); err != nil {
				return "", err
			}
			conflicted++
			continue
		}
		options.logf("move to trash %s", base.Path)
		if er = deleteBaseline(ctx, db, m.ID, base.Path); er != nil {
			return "", er
		}
		delete(baselineByPath, base.Path)
		if err := clearConflict(ctx, db, m.ID, base.Path); err != nil {
			return "", err
		}
	}
	// Upload new local files only after the remote tree has been completely listed.
	// An included child may need parents that were skipped by an exclusion.
	var ensureRemoteDir func(string) error
	ensureRemoteDir = func(rel string) error {
		if rel == "." || remoteDirs[rel] {
			return nil
		}
		if err := ensureRemoteDir(path.Dir(rel)); err != nil {
			return err
		}
		target, er := childURL(root, rel)
		if er != nil {
			return er
		}
		req, er := http.NewRequestWithContext(ctx, "MKCOL", target, nil)
		if er != nil {
			return er
		}
		req.SetBasicAuth(a.Username, string(pwd))
		res, er := client.Do(req)
		if er != nil {
			return er
		}
		res.Body.Close()
		if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusMethodNotAllowed {
			return fmt.Errorf("MKCOL %s: %s", rel, res.Status)
		}
		options.logf("create directory %s", rel)
		remoteDirs[rel] = true
		return nil
	}

	var newFiles []string
	localEntries := 0
	err = filepath.WalkDir(local, func(p string, d os.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return walkErr
		}
		localEntries++
		if options.activity != nil {
			options.activity(fmt.Sprintf("Scanning local folder · %d entries · %d uploaded, %d downloaded", localEntries, uploaded, downloaded))
		}
		if p == local {
			return nil
		}
		rel, er := filepath.Rel(local, p)
		if er != nil {
			return er
		}
		rel = filepath.ToSlash(rel)
		if isTempName(rel) {
			// Partial download left by an interrupted run. The mapping lock means no transfer owns it.
			if !d.IsDir() {
				_ = os.Remove(p)
				return nil
			}
			return filepath.SkipDir
		}
		if excluded, descend := excludedPath(rel, rules); excluded {
			if d.IsDir() && !descend {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return ensureRemoteDir(rel)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unsupported local file type: %s", p)
		}
		if _, ok := remote[rel]; ok {
			return nil
		}
		if _, known := baselineByPath[rel]; known {
			// The history pass above already trashed it or recorded its conflict, once, with its own reason.
			return nil
		}
		newFiles = append(newFiles, rel)
		return nil
	})
	if err != nil {
		return "", err
	}
	for index, rel := range newFiles {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		p := filepath.Join(local, filepath.FromSlash(rel))
		target, er := childURL(root, rel)
		if er != nil {
			return "", er
		}
		if er = ensureRemoteDir(path.Dir(rel)); er != nil {
			return "", er
		}
		if hasSymlinkComponent(local, rel) {
			return "", fmt.Errorf("unsafe upload path: %s", rel)
		}
		info, er := os.Lstat(p)
		if er != nil {
			return "", er
		}
		options.logf("upload %s", rel)
		etag, h, er := upload(ctx, client, a, pwd, target, p, "*", options.transfer("Uploading", rel, index+1, len(newFiles), info.Size()))
		if er != nil {
			if errors.Is(er, errPrecondition) {
				options.logf("conflict %s: remote file already exists", rel)
				if err := recordConflict(ctx, db, m.ID, rel, "remote file already exists"); err != nil {
					return "", err
				}
				conflicted++
				continue
			}
			return "", er
		}
		if er = saveBaseline(ctx, db, m.ID, rel, etag, h); er != nil {
			return "", er
		}
		baselineByPath[rel] = baselineEntry{rel, etag, h}
		if err := clearConflict(ctx, db, m.ID, rel); err != nil {
			return "", err
		}
		uploaded++
	}
	message = fmt.Sprintf("%d files listed · %d downloaded, %d uploaded, %d conflicts", len(remote), downloaded, uploaded, conflicted)
	return message, nil
}

var errPrecondition = errors.New("precondition failed")

func (Service) RemoteFolders(accountID, relative string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	all, err := accounts(ctx)
	if err != nil {
		return nil, err
	}
	for _, account := range all {
		if account.ID != accountID {
			continue
		}
		target, err := remoteFolderURL(account, relative)
		if err != nil {
			return nil, err
		}
		pwd, err := loadCredential(account.ID)
		if err != nil {
			return nil, err
		}
		defer clear(pwd)
		target = ensureSlash(target)
		rows, err := propfind(ctx, davClient, account, pwd, target, "1")
		if err != nil {
			return nil, err
		}
		base, err := url.Parse(target)
		if err != nil {
			return nil, err
		}
		names := []string{}
		for _, row := range rows {
			for _, props := range row.Props {
				if props.Prop.Resource.Collection == nil {
					continue
				}
				child, err := base.Parse(row.Href)
				if err != nil {
					return nil, err
				}
				if sameURL(target, child.String()) {
					break
				}
				name, err := relativeURL(target, child.String())
				if err != nil {
					return nil, err
				}
				if !strings.Contains(name, "/") && strings.TrimSpace(name) == name {
					names = append(names, name)
				}
				break
			}
		}
		slices.Sort(names)
		return slices.Compact(names), nil
	}
	return nil, errors.New("account does not exist")
}

// listWorkers bounds concurrent depth-one PROPFIND requests during a recursive listing.
const listWorkers = 4

// propfindTimeout stops one stalled directory listing from blocking the whole scan.
const propfindTimeout = 3 * time.Minute

func propfindBatch(ctx context.Context, c *http.Client, a Account, pwd []byte, targets []string) ([][]davResponse, []error) {
	results := make([][]davResponse, len(targets))
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func(i int, target string) {
			defer wg.Done()
			results[i], errs[i] = propfind(ctx, c, a, pwd, target, "1")
		}(i, target)
	}
	wg.Wait()
	return results, errs
}

func propfind(ctx context.Context, c *http.Client, a Account, pwd []byte, target, depth string) ([]davResponse, error) {
	body := `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:getetag/><d:resourcetype/></d:prop></d:propfind>`
	ctx, cancel := context.WithTimeout(ctx, propfindTimeout)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, "PROPFIND", target, strings.NewReader(body))
	if e != nil {
		return nil, e
	}
	req.SetBasicAuth(a.Username, string(pwd))
	req.Header.Set("Depth", depth)
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	res, e := c.Do(req)
	if e != nil {
		return nil, e
	}
	defer res.Body.Close()
	if res.StatusCode != 207 {
		return nil, statusError("PROPFIND", target, res)
	}
	return decodeMultistatus(res.Body)
}

// Resource limits for one directory listing. The body streams, so the total size is unbounded;
// each entry and the entry count are not.
const (
	maxListingEntryBytes = 1 << 20
	maxListingEntries    = 5_000_000
)

type entryLimit struct {
	r io.Reader
	n int64
}

func (l *entryLimit) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > maxListingEntryBytes {
		return n, fmt.Errorf("directory listing entry larger than %s", formatBytes(maxListingEntryBytes))
	}
	return n, err
}

// decodeMultistatus reads responses one at a time, so a very large folder needs no single large buffer.
func decodeMultistatus(r io.Reader) ([]davResponse, error) {
	lim := &entryLimit{r: r}
	dec := xml.NewDecoder(lim)
	var out []davResponse
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "response" {
			var resp davResponse
			if err := dec.DecodeElement(&resp, &se); err != nil {
				return nil, err
			}
			if len(out) >= maxListingEntries {
				return nil, fmt.Errorf("directory has more than %d entries", maxListingEntries)
			}
			out = append(out, resp)
			lim.n = 0
		}
	}
}
func fetchRemote(parent context.Context, c *http.Client, a Account, pwd []byte, remote, etag string, dst io.Writer, progress func(int64, int64, bool)) error {
	ctx, touch, done := stallGuard(parent)
	defer done()
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, remote, nil)
	if e != nil {
		return e
	}
	req.SetBasicAuth(a.Username, string(pwd))
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	res, e := c.Do(req)
	if e != nil {
		return stalled(e, parent, ctx)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusPreconditionFailed {
		return errPrecondition
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return statusError("GET", remote, res)
	}
	reader := &progressReader{r: res.Body, total: res.ContentLength, cb: progress, touch: touch}
	_, e = io.Copy(dst, reader)
	if progress != nil {
		progress(reader.n, reader.total, true)
	}
	return stalled(e, parent, ctx)
}

// tempPrefix marks the client's own partial downloads. Sync never uploads or downloads such names.
const tempPrefix = ".gfsync-"

func isTempName(rel string) bool {
	return strings.HasPrefix(path.Base(filepath.ToSlash(rel)), tempPrefix)
}

// errLocalChanged means the destination changed while its replacement downloaded.
var errLocalChanged = errors.New("local file changed during download")

// fileSnap records what a destination looked like when the sync decided to replace it.
type fileSnap struct {
	exists bool
	size   int64
	mtime  int64
}

func snapOf(p string) (fileSnap, error) {
	info, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return fileSnap{}, nil
	}
	if err != nil {
		return fileSnap{}, err
	}
	return fileSnap{true, info.Size(), info.ModTime().UnixNano()}, nil
}

// download fetches into a temp file and renames it over local. When before is set, the rename
// happens only if local still matches it; otherwise the temp file is dropped and errLocalChanged
// returned, leaving both versions intact (local on disk, remote on the server).
// It returns the hash of the bytes received.
func download(ctx context.Context, c *http.Client, a Account, pwd []byte, remote, local, etag string, before *fileSnap, progress func(int64, int64, bool)) (string, error) {
	if e := os.MkdirAll(filepath.Dir(local), 0700); e != nil {
		return "", e
	}
	f, e := os.CreateTemp(filepath.Dir(local), tempPrefix+"*")
	if e != nil {
		return "", e
	}
	name := f.Name()
	defer os.Remove(name)
	digest := sha256.New()
	e = fetchRemote(ctx, c, a, pwd, remote, etag, io.MultiWriter(f, digest), progress)
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return "", e
	}
	if ce != nil {
		return "", ce
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if before != nil {
		now, err := snapOf(local)
		if err != nil {
			return "", err
		}
		if now != *before {
			return "", errLocalChanged
		}
	}
	// shortcut: a write landing between this check and the rename is still lost; close it with a cross-process lock plus renameat2(RENAME_NOREPLACE) if that ever matters.
	return hex.EncodeToString(digest.Sum(nil)), os.Rename(name, local)
}

// upload sends the file and returns the ETag from the PUT response and the hash of the bytes sent.
// Both describe exactly the version the server stored, so the baseline cannot name another writer's version.
func upload(parent context.Context, c *http.Client, a Account, pwd []byte, remote, local, etag string, progress func(int64, int64, bool)) (string, string, error) {
	f, e := os.Open(local)
	if e != nil {
		return "", "", e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return "", "", e
	}
	ctx, touch, done := stallGuard(parent)
	defer done()
	digest := sha256.New()
	reader := &progressReader{r: io.TeeReader(f, digest), total: info.Size(), cb: progress, touch: touch}
	req, e := http.NewRequestWithContext(ctx, http.MethodPut, remote, io.NopCloser(reader))
	if e != nil {
		return "", "", e
	}
	req.SetBasicAuth(a.Username, string(pwd))
	req.ContentLength = info.Size()
	if etag == "*" {
		req.Header.Set("If-None-Match", "*")
	} else if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	res, e := c.Do(req)
	if e != nil {
		return "", "", stalled(e, parent, ctx)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusPreconditionFailed {
		return "", "", errPrecondition
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", "", statusError("PUT", remote, res)
	}
	if reader.n != info.Size() {
		return "", "", fmt.Errorf("PUT %s: file changed size during upload", remote)
	}
	if progress != nil {
		progress(reader.n, reader.total, true)
	}
	newETag := res.Header.Get("ETag")
	if newETag == "" {
		// shortcut: a server that omits the PUT ETag gets a separate HEAD, which can name another writer's version; upgrade by requiring the header.
		if newETag, e = head(ctx, c, a, pwd, remote); e != nil {
			return "", "", e
		}
	}
	return newETag, hex.EncodeToString(digest.Sum(nil)), nil
}

// cliMode is set by runCLI. The CLI has no GUI event loop, and mygo's trash call waits for one forever.
var cliMode bool

// trashItem moves a local file or folder to the trash. A variable so tests can record calls instead.
// shortcut: CLI mode keeps the local file and records a conflict instead of trashing; upgrade by trashing without the GUI loop.
var trashItem = func(p string) error {
	if cliMode {
		return errors.New("CLI cannot move to trash; file kept, review in the desktop app")
	}
	return mygo.Shell.TrashItem(p)
}

func deleteRemote(ctx context.Context, c *http.Client, a Account, pwd []byte, remote, etag string) error {
	req, e := http.NewRequestWithContext(ctx, http.MethodDelete, remote, nil)
	if e != nil {
		return e
	}
	req.SetBasicAuth(a.Username, string(pwd))
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	res, e := c.Do(req)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusPreconditionFailed {
		return errPrecondition
	}
	if res.StatusCode == http.StatusNotFound {
		return nil
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return statusError("DELETE", remote, res)
	}
	return nil
}
func head(ctx context.Context, c *http.Client, a Account, pwd []byte, target string) (string, error) {
	req, e := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if e != nil {
		return "", e
	}
	req.SetBasicAuth(a.Username, string(pwd))
	res, e := c.Do(req)
	if e != nil {
		return "", e
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", fmt.Errorf("HEAD %s: %s", target, res.Status)
	}
	return res.Header.Get("ETag"), nil
}
func baseline(ctx context.Context, db *sql.DB, id, rel string) (string, string, error) {
	r, e := queryRows(ctx, db, "SELECT etag,hash FROM baseline WHERE mapping_id=? AND path=?", id, rel)
	if e != nil {
		return "", "", e
	}
	if len(r) == 0 {
		return "", "", nil
	}
	return r[0][0].(string), r[0][1].(string), nil
}
func saveBaseline(ctx context.Context, db *sql.DB, id, rel, etag, h string) error {
	_, e := db.ExecContext(ctx, "INSERT OR REPLACE INTO baseline(mapping_id,path,etag,hash) VALUES(?,?,?,?)", id, rel, etag, h)
	return e
}
func recordConflict(ctx context.Context, db *sql.DB, id, rel, reason string) error {
	_, err := db.ExecContext(ctx, "INSERT OR REPLACE INTO conflicts(mapping_id,path,reason) VALUES(?,?,?)", id, rel, reason)
	return err
}
func clearConflict(ctx context.Context, db *sql.DB, id, rel string) error {
	if _, err := db.ExecContext(ctx, "DELETE FROM conflict_versions WHERE mapping_id=? AND path=?", id, rel); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, "DELETE FROM conflicts WHERE mapping_id=? AND path=?", id, rel)
	return err
}

// recordConflictAt records a conflict together with the versions the user will review:
// the server ETag and the hash of the local file ("" when absent). A decision applies only
// while both still match.
func recordConflictAt(ctx context.Context, db *sql.DB, id, rel, reason, etag, localPath string) error {
	hash := ""
	if info, err := os.Lstat(localPath); err == nil && info.Mode().IsRegular() {
		if hash, err = fileHash(ctx, localPath); err != nil {
			return err
		}
	}
	if err := recordConflict(ctx, db, id, rel, reason); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, "INSERT OR REPLACE INTO conflict_versions(mapping_id,path,etag,hash) VALUES(?,?,?,?)", id, rel, etag, hash)
	return err
}

// cachedHash returns the file's hash, reusing the stored one while size and mtime are unchanged.
// shortcut: trusts size+mtime, so a same-size rewrite within the same mtime tick is missed; upgrade to rehash on any stat change if that ever matters.
func cachedHash(ctx context.Context, db *sql.DB, id, rel, p string) (string, error) {
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	mtime := info.ModTime().UnixNano()
	rows, err := queryRows(ctx, db, "SELECT size,mtime,hash FROM filestat WHERE mapping_id=? AND path=?", id, rel)
	if err != nil {
		return "", err
	}
	if len(rows) == 1 && rows[0][0].(int64) == info.Size() && rows[0][1].(int64) == mtime {
		return rows[0][2].(string), nil
	}
	h, err := fileHash(ctx, p)
	if err != nil {
		return "", err
	}
	_, err = db.ExecContext(ctx, "INSERT OR REPLACE INTO filestat(mapping_id,path,size,mtime,hash) VALUES(?,?,?,?,?)", id, rel, info.Size(), mtime, h)
	return h, err
}

func fileHash(ctx context.Context, p string) (string, error) {
	f, e := os.Open(p)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		start := time.Now()
		n, err := f.Read(buf)
		h.Write(buf[:n])
		cpuPause(time.Since(start))
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func childURL(root, rel string) (string, error) {
	u, e := url.Parse(root)
	if e != nil {
		return "", e
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	base := strings.TrimRight(u.EscapedPath(), "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid remote path %q", rel)
		}
		base += "/" + url.PathEscape(part)
	}
	u.RawPath = base
	decoded, e := url.PathUnescape(base)
	if e != nil {
		return "", e
	}
	u.Path = decoded
	return u.String(), nil
}
func relativeURL(root, item string) (string, error) {
	r, e := url.Parse(root)
	if e != nil {
		return "", e
	}
	i, e := url.Parse(item)
	if e != nil {
		return "", e
	}
	if !strings.EqualFold(r.Scheme, i.Scheme) || !strings.EqualFold(r.Host, i.Host) {
		return "", fmt.Errorf("server returned a URL outside the configured server: %s", item)
	}
	base := strings.TrimSuffix(r.Path, "/") + "/"
	if !strings.HasPrefix(i.Path, base) {
		return "", fmt.Errorf("server returned path outside remote root: %s", item)
	}
	rel := strings.TrimPrefix(i.Path, base)
	if strings.HasSuffix(rel, "/") {
		rel = strings.TrimSuffix(rel, "/")
	}
	if rel == "" || path.IsAbs(rel) || strings.ContainsAny(rel, "\\:\x00") {
		return "", fmt.Errorf("invalid remote path %q", rel)
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid remote path %q", rel)
		}
	}
	return rel, nil
}
func sameURL(a, b string) bool {
	ua, e := url.Parse(a)
	if e != nil {
		return false
	}
	ub, e := url.Parse(b)
	return e == nil && ua.Host == ub.Host && strings.TrimSuffix(ua.Path, "/") == strings.TrimSuffix(ub.Path, "/")
}
func ensureSlash(s string) string {
	if strings.HasSuffix(s, "/") {
		return s
	}
	return s + "/"
}
func within(root, p string) bool {
	rel, e := filepath.Rel(root, p)
	return e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func hasSymlinkComponent(root, rel string) bool {
	if info, err := os.Lstat(root); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	current := root
	parts := strings.Split(filepath.FromSlash(rel), string(filepath.Separator))
	for _, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}
