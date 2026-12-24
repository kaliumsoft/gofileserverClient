package main

import (
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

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
	Length    string   `xml:"getcontentlength"`
	Checksums []string `xml:"checksums>checksum"`
}

// remoteFile is one file or folder in a listing. Rel is relative to the sync folder; its own root has "".
type remoteFile struct {
	URL  string
	Rel  string
	ETag string
	Dir  bool
	// Size and Checksum are what the server says about a file: -1 and "" when it says nothing.
	Size     int64
	Checksum string
}

// davTransport keeps a connection for each listing or download worker: the default keeps 2, so most requests opened a new one.
func davTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = listWorkers
	return t
}

var davClient = &http.Client{
	Transport:     countingTransport{davTransport()},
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
	finished      *int // counts finished transfers, so a retry can tell a slow link from a dead one
	quick         bool // only local files changed: unchanged server folders are not listed again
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
	short error // replaces io.EOF when the data ends before total
}

// stallTimeout cancels a transfer that moves no bytes for this long.
var stallTimeout = 2 * time.Minute

// errStalled marks a transfer cancelled by the stall timer.
var errStalled = errors.New("transfer stalled")

// stallGuard returns a context that is cancelled after stallTimeout without progress.
// touch restarts the timer with the time allowed until the next progress; done releases it.
func stallGuard(parent context.Context) (ctx context.Context, touch func(time.Duration), done func()) {
	ctx, cancel := context.WithCancel(parent)
	timer := time.AfterFunc(stallTimeout, cancel)
	return ctx, func(limit time.Duration) { timer.Reset(limit) }, func() { timer.Stop(); cancel() }
}

// stalled turns a cancellation caused by the stall timer into a readable error.
func stalled(err error, parent, guard context.Context) error {
	if err != nil && guard.Err() != nil && parent.Err() == nil {
		return fmt.Errorf("%w: no data or answer from the server in time", errStalled)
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
	if err == io.EOF && r.short != nil && r.n < r.total {
		err = r.short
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
		byServer := map[string]int{}
		for i, m := range ms {
			server := strings.ToLower(serverHost(m.Remote))
			b, ok := byServer[server]
			if !ok {
				b = len(batches)
				byServer[server] = b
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
// The budget counts only the waiting, and starts again whenever a file gets through.
// Finished files are kept in the baseline, so each attempt resumes where the last one stopped.
var (
	cliRetryBase   = 5 * time.Second
	cliRetryMax    = 2 * time.Minute
	cliRetryBudget = 30 * time.Minute
)

func syncWithRetry(ctx context.Context, m Mapping, a Account, options syncOptions, board *statusBoard) (string, error) {
	var waited time.Duration
	delay := cliRetryBase
	for {
		finished := 0
		options.finished = &finished
		msg, err := syncMappingWithOptions(ctx, m, a, options)
		if finished > 0 {
			waited, delay = 0, cliRetryBase // it got further, so this is a new outage
		}
		if err == nil || !isConnectionLoss(err) || ctx.Err() != nil || waited+delay > cliRetryBudget {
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
		waited += delay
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
		if _, err := os.Lstat(filepath.Join(local, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			return false, nil // present, or not certainly missing
		}
		missing = true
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
	if err := m.historyErr(); err != nil {
		return "", err
	}
	decisions := pendingResolutions(m.ID)
	global, errRules := (Service{}).GlobalExclusions()
	if errRules != nil {
		return "", errRules
	}
	rules := append(strings.Split(global, "\n"), m.Exclusions...)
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
	if hasSymlinkComponent(local, ".") {
		return "", errors.New("local sync folder cannot be a symbolic link")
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
	// Read once: a query per file makes every check of a big folder slow.
	stats, e := loadFileStats(ctx, db, m.ID)
	if e != nil {
		return "", e
	}
	listed, e := loadConflicts(ctx, db, m.ID)
	if e != nil {
		return "", e
	}
	folders, e := loadFolders(ctx, db, m.ID)
	if e != nil {
		return "", e
	}
	if options.activity != nil {
		options.activity(fmt.Sprintf("Local folder ready. %d files in sync history. Listing remote files…", len(baseEntries)))
	}
	remote := map[string]remoteFile{}
	remoteDirs := map[string]bool{}
	downloaded, uploaded, conflicted, notSynced := 0, 0, 0, 0
	// held has the paths this run listed as a conflict or as not synced. Nothing at or below them is touched.
	held := map[string]bool{}
	isHeld := func(rel string) bool {
		for ; rel != "."; rel = path.Dir(rel) {
			if held[rel] {
				return true
			}
		}
		return false
	}
	// Every conflict in this run records the server and local versions it describes, so a later decision can be checked against them.
	recordConflict := func(rel, reason string) error {
		hash := ""
		p := filepath.Join(local, filepath.FromSlash(rel))
		if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() {
			if hash, err = cachedHash(ctx, db, stats, m.ID, rel, p); err != nil {
				return err
			}
		}
		options.logf("conflict %s: %s", rel, reason)
		held[rel] = true
		conflicted++
		return recordConflictAt(ctx, db, m.ID, rel, reason, remote[rel].ETag, hash)
	}
	// problem keeps one path from ending the run: it is listed with its cause, and everything else goes on.
	problem := func(rel string, err error) error {
		if err == nil || stopsSync(err) {
			return err
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil // went away since it was listed; the next run sees that
		}
		options.logf("not synced %s: %v", rel, err)
		held[rel] = true
		notSynced++
		return recordConflictAt(ctx, db, m.ID, rel, notSyncedPrefix+reasonFor(err), "", "")
	}
	// settled takes a path off the list of conflicts, together with a choice made for it.
	// It and transferred also save after a pause: the file is already in place.
	settled := func(rel string) error {
		if _, ok := listed[rel]; !ok {
			return nil
		}
		delete(listed, rel)
		forgetResolution(m.ID, rel)
		return clearConflict(context.WithoutCancel(ctx), db, m.ID, rel)
	}
	// transferred stores a finished transfer, so neither a retry nor the next run repeats it.
	transferred := func(rel, etag string, st fileStat) error {
		if options.finished != nil {
			*options.finished++
		}
		if err := saveTransfer(context.WithoutCancel(ctx), db, m.ID, rel, etag, st); err != nil {
			return err
		}
		return settled(rel)
	}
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
	// A quick run takes a folder with an unchanged ETag from the list of an earlier run instead of asking the server.
	var stored map[string]storedListing
	if options.quick {
		if stored, e = loadListings(ctx, db, m.ID); e != nil {
			return "", e
		}
	}
	found := map[string]storedListing{} // the lists to keep for the next quick run
	fresh := map[string]bool{}          // for each folder seen: whether the server listed it in this run
	queue := []remoteFile{{URL: root}}
	// accept takes the entries of one folder, from the server or from an earlier run.
	accept := func(entries []remoteFile) error {
		for _, r := range entries {
			if isTempName(r.Rel) {
				continue
			}
			if excluded, descend := excludedPath(r.Rel, rules); excluded && !(r.Dir && descend) {
				continue
			}
			if reason := badName(runtime.GOOS, r.Rel); reason != "" {
				if err := problem(r.Rel, errors.New(reason)); err != nil {
					return err
				}
				continue
			}
			if r.Dir {
				remoteDirs[r.Rel] = true
				queue = append(queue, r)
			} else {
				remote[r.Rel] = r
			}
		}
		return nil
	}

	for len(queue) > 0 {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		// Folders from an earlier run need no request, so they take no place in the batch.
		var batch []remoteFile
		for len(queue) > 0 && len(batch) < listWorkers && ctx.Err() == nil {
			current := queue[0]
			queue = queue[1:]
			// The root is always listed: it has no ETag here.
			if l, ok := stored[current.Rel]; ok && current.ETag != "" && l.etag == current.ETag {
				if entries, ok := storedEntries(root, current.Rel, l.entries); ok {
					found[current.Rel], fresh[current.Rel] = l, false
					foldersListed++
					listing()
					if err := accept(entries); err != nil {
						return "", err
					}
					continue
				}
			}
			batch = append(batch, current)
		}
		listing()
		results, errs := listBatch(ctx, client, a, pwd, root, batch)
		foldersListed += len(batch)
		for i, current := range batch {
			fresh[current.Rel] = errs[i] == nil
			if errs[i] != nil {
				if current.Rel == "" {
					return "", errs[i]
				}
				// Without its list, nothing in this folder may look deleted.
				if err := problem(current.Rel, errs[i]); err != nil {
					return "", err
				}
				continue
			}
			// current.ETag is the one from the list of the parent. The folder's own answer has a different one.
			if current.ETag != "" {
				if entries, ok := encodeEntries(current.Rel, results[i]); ok {
					found[current.Rel] = storedListing{current.ETag, entries}
				}
			}
			if err := accept(results[i]); err != nil {
				return "", err
			}
		}
	}
	if !options.quick {
		if stored, e = loadListings(ctx, db, m.ID); e != nil {
			return "", e
		}
	}
	if err := saveListings(ctx, db, m.ID, stored, found); err != nil {
		return "", err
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
	// An empty sync folder is more often a disk that is not mounted than folders deleted on purpose, so they come back.
	if options.missingAction == "download" || (options.missingAction == "" && isEmptyDir(local)) {
		if _, err := db.ExecContext(ctx, "DELETE FROM folders WHERE mapping_id=?", m.ID); err != nil {
			return "", err
		}
		clear(folders)
	}
	dirs, files := slices.Sorted(maps.Keys(remoteDirs)), slices.Sorted(maps.Keys(remote)) // parents first
	spellings := map[string][]string{}
	for _, rel := range slices.Concat(dirs, files) {
		key := foldName(rel)
		spellings[key] = append(spellings[key], rel)
	}
	// owner returns the name on the server that has the place of rel on this disk. A disk that ignores case has one place for
	// "Foo.txt" and "foo.txt": it belongs to the one with a sync history, else to the first.
	owner := func(rel string) string {
		found := ""
		for _, name := range spellings[foldName(rel)] {
			if path.Dir(name) != path.Dir(rel) || (name != rel && !sameEntry(local, name, rel)) {
				continue
			}
			if _, synced := baselineByPath[name]; synced || folders[name] {
				return name
			}
			found = cmp.Or(found, name)
		}
		return cmp.Or(found, rel)
	}
	// serverName returns how the server writes a path that this disk may write in other upper and lower case.
	var serverName func(string) string
	serverName = func(rel string) string {
		if dir := path.Dir(rel); dir != "." {
			rel = path.Join(serverName(dir), path.Base(rel))
		}
		return owner(rel)
	}
	// listedNow reports whether a path that is not in the lists is really gone: the nearest folder above it that this run saw
	// was listed by the server just now. A list from an earlier run may be old, so it never takes a local file or folder away.
	listedNow := func(rel string) bool {
		for dir := path.Dir(serverName(rel)); dir != "."; dir = path.Dir(dir) {
			if now, seen := fresh[dir]; seen {
				return now
			}
		}
		return true // the root
	}
	// A name without a place on this disk loses its history, or it would look deleted here once the other one is gone.
	noPlace := func(rel string) error {
		if err := forgetHistory(ctx, m.ID, []string{rel}); err != nil {
			return err
		}
		return errSameName
	}
	// A folder both sides had after the last run and only one side has now was deleted there.
	var goneLocally, goneRemotely []string
	prepareFolder := func(rel string) error {
		dir := filepath.Join(local, filepath.FromSlash(rel))
		if !within(local, dir) || hasSymlinkComponent(local, rel) {
			return errSpecialFile
		}
		if owner(rel) != rel {
			return noPlace(rel)
		}
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) && folders[rel] {
			goneLocally = append(goneLocally, rel)
			return nil
		}
		if err == nil && !info.IsDir() {
			return errors.New("a local file has the same name as this folder")
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		// One line for a folder that cannot be read, instead of one for every file in it.
		f, err := os.Open(dir)
		if err != nil {
			return err
		}
		return f.Close()
	}
	for _, rel := range dirs {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if excluded, _ := excludedPath(rel, rules); excluded || isHeld(rel) {
			continue
		}
		if err := problem(rel, prepareFolder(rel)); err != nil {
			return "", err
		}
	}
	checked := 0
	var deletions []string
	var downloads []pendingDownload
	// syncRemoteFile handles one file that the server has. A plain download is only listed, for downloadAll.
	syncRemoteFile := func(rel string, r remoteFile) error {
		p := filepath.Join(local, filepath.FromSlash(rel))
		if !within(local, p) || hasSymlinkComponent(local, rel) {
			return errSpecialFile
		}
		if owner(rel) != rel {
			return noPlace(rel)
		}
		old := baselineByPath[rel]
		info, statErr := os.Lstat(p)
		exists := statErr == nil
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		before := fileSnap{}
		if exists {
			if info.IsDir() {
				return errors.New("a local folder has the same name as this file")
			}
			if !info.Mode().IsRegular() {
				return errSpecialFile
			}
			before = fileSnap{true, info.Size(), info.ModTime().UnixNano()}
		}
		differs := "both sides changed"
		if old.Hash == "" {
			differs = "local file already exists"
		}
		if d, ok := decisions[rel]; ok {
			err := applyResolution(ctx, db, client, a, pwd, m.ID, rel, r, p, d, options)
			if err != nil && stopsSync(err) {
				return err // the choice waits for the next run
			}
			forgetResolution(m.ID, rel)
			if err == nil {
				return settled(rel)
			}
			if !errors.Is(err, errReviewOutdated) {
				return recordConflict(rel, "choice not applied: "+reasonFor(err))
			}
			// After a lost reply the server already has the chosen version, so both sides are compared again.
			differs = "choice not applied: " + err.Error()
		}
		remoteChanged := old.ETag == "" || r.ETag != old.ETag
		if !exists && old.ETag != "" {
			if remoteChanged {
				return recordConflict(rel, "local file was deleted after the remote version changed; remote file preserved")
			}
			deletions = append(deletions, rel)
			return nil
		}
		if exists {
			hash, err := cachedHash(ctx, db, stats, m.ID, rel, p)
			if err != nil {
				return err
			}
			localChanged := hash != old.Hash
			if localChanged && remoteChanged {
				if c, ok := listed[rel]; ok && c.reason == differs && c.etag != "" && c.etag == r.ETag && c.hash == hash {
					// An earlier run compared exactly these two versions. Other reasons are recorded without a comparison.
					held[rel] = true
					conflicted++
					return nil
				}
				// Without history, or after a lost reply, both sides can hold the same bytes. Compare before asking.
				equal, known, err := listedMatch(ctx, p, stats[rel], r)
				if err != nil {
					return err
				}
				if now, err := snapOf(p); err != nil {
					return err
				} else if now != before {
					return errLocalChanged
				}
				// "Equal" sets a new baseline, so a list from an earlier run is not enough for it: the server has to confirm.
				if !known || (equal && !listedNow(rel)) {
					digest := sha256.New()
					if _, err := fetchRemote(ctx, client, a, pwd, r.URL, r.ETag, digest, options.transfer("Comparing", rel, checked, len(remote), -1)); err != nil {
						return err
					}
					equal = hash == hex.EncodeToString(digest.Sum(nil))
				}
				if equal {
					if err := saveBaseline(ctx, db, m.ID, rel, r.ETag, hash); err != nil {
						return err
					}
					return settled(rel)
				}
				return recordConflict(rel, differs)
			}
			if localChanged {
				options.logf("upload %s", rel)
				etag, sent, err := upload(ctx, client, a, pwd, r.URL, p, old.ETag, options.transfer("Uploading", rel, checked, len(remote), info.Size()))
				if errors.Is(err, errPrecondition) {
					return recordConflict(rel, "remote changed during upload")
				}
				if err != nil {
					return err
				}
				uploaded++
				// sent.hash is of the bytes sent, so an edit made during upload shows up as a local change next sync.
				return transferred(rel, etag, sent)
			}
			if !remoteChanged {
				return settled(rel)
			}
		}
		downloads = append(downloads, pendingDownload{rel, p, r, before})
		return nil
	}
	for _, rel := range files {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		checked++
		if options.activity != nil {
			options.activity(rel + "\n" + fmt.Sprintf("Checking remote file %d of %d", checked, len(remote)))
		}
		if isHeld(rel) {
			continue
		}
		if err := problem(rel, syncRemoteFile(rel, remote[rel])); err != nil {
			return "", err
		}
	}
	// The downloads have one status line. It belongs to the oldest one running; status guards it, running and the output.
	var status sync.Mutex
	var running []int // numbers of the running downloads, oldest first
	started := 0
	// downloadAll works off a list, a few files at once. Only download() runs on other goroutines.
	// It returns the first error that ends the run, and never before every download has ended.
	downloadAll := func(list []pendingDownload, workers int) error {
		workCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		type result struct {
			pendingDownload
			number   int
			received fileStat
			err      error
		}
		results := make(chan result)
		var stop error
		stopRun := func(err error) {
			if err != nil && stop == nil {
				stop = err
				cancel()
			}
		}
		active := 0
		// Held except while waiting, so what is logged here does not mix with the progress.
		status.Lock()
		defer status.Unlock()
		for {
			for active < workers && len(list) > 0 && stop == nil && ctx.Err() == nil {
				d := list[0]
				list = list[1:]
				started++
				// Looked at again: a folder above may have become a link while the file waited.
				if hasSymlinkComponent(local, d.rel) {
					stopRun(problem(d.rel, errSpecialFile))
					continue
				}
				number := started
				running = append(running, number)
				// transfer announces the file at once, which only the oldest may do.
				shown, announcing := options, true
				if options.activity != nil {
					shown.activity = func(text string) {
						if !announcing || running[0] == number {
							options.activity(text)
						}
					}
				}
				report := shown.transfer("Downloading", d.rel, number, len(downloads), -1)
				announcing = false
				var progress func(int64, int64, bool)
				if report != nil {
					progress = func(current, total int64, done bool) {
						if done {
							status.Lock()
						} else if !status.TryLock() {
							return // the status line can miss a step, the transfer must not wait for it
						}
						defer status.Unlock()
						// The CLI also gets the last line of the others.
						if running[0] == number || (done && options.output != nil) {
							report(current, total, done)
						}
					}
				}
				options.logf("download %s", d.rel)
				active++
				go func() {
					received, err := download(workCtx, client, a, pwd, d.r.URL, d.path, d.r.ETag, &d.before, progress)
					results <- result{d, number, received, err}
				}()
			}
			if active == 0 {
				break
			}
			status.Unlock()
			done := <-results
			status.Lock()
			active--
			running = slices.DeleteFunc(running, func(n int) bool { return n == done.number })
			err := done.err
			// After a stop or a pause, an error only says that the download was cut off. The next run takes the file up again.
			if err != nil && (stop != nil || ctx.Err() != nil) {
				continue
			}
			switch {
			case errors.Is(err, errLocalChanged):
				err = recordConflict(done.rel, "local file changed while the remote version downloaded; both kept")
			case err == nil:
				downloaded++
				err = transferred(done.rel, done.r.ETag, done.received)
			}
			stopRun(problem(done.rel, err))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return stop
	}
	var small, large []pendingDownload
	for _, d := range downloads {
		if d.r.Size >= 0 && d.r.Size <= smallDownload {
			small = append(small, d)
		} else {
			large = append(large, d)
		}
	}
	if err := downloadAll(small, downloadWorkers); err != nil {
		return "", err
	}
	if err := downloadAll(large, 1); err != nil {
		return "", err
	}
	// Content of the files that are gone here and will be deleted on the server.
	goneHere := map[string]bool{}
	for _, rel := range deletions {
		goneHere[baselineByPath[rel].Hash] = true
	}
	// syncDeletedRemote handles one file of the sync history that the server no longer has.
	syncDeletedRemote := func(base baselineEntry) error {
		rel := base.Path
		p := filepath.Join(local, filepath.FromSlash(rel))
		// An ancestor symlink would redirect Lstat and trash outside the sync folder.
		if dir := path.Dir(rel); !within(local, p) || (dir != "." && hasSymlinkComponent(local, dir)) {
			return errSpecialFile
		}
		forget := func() error {
			if err := deleteBaseline(ctx, db, m.ID, rel); err != nil {
				return err
			}
			delete(baselineByPath, rel)
			return settled(rel)
		}
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || (err == nil && !info.Mode().IsRegular()) {
			return forget() // gone on both sides; whatever has the name now is new
		}
		if err != nil {
			return err
		}
		if _, renamed := remote[serverName(rel)]; renamed {
			return forget() // only its case changed on the server, so this file is the one compared above
		}
		if d, ok := decisions[rel]; ok {
			forgetResolution(m.ID, rel)
			match, err := d.matchesReview(ctx, "", p)
			if err != nil {
				return err
			}
			if !match {
				return recordConflict(rel, "choice not applied: changed since you reviewed it; review again")
			}
			if d.action == resolveKeepRemote {
				// The server deletion wins: trash the local copy.
				if err := trashItem(p); err != nil {
					return recordConflict(rel, "local file could not be moved to trash: "+err.Error())
				}
				options.logf("move to trash %s", rel)
			} else {
				options.logf("resolve %s: upload local as new file", rel)
			}
			// Keep local and keep both forget the history; the upload pass sends the file as new.
			return forget()
		}
		before := stats[rel]
		hash, err := cachedHash(ctx, db, stats, m.ID, rel, p)
		if err != nil {
			return err
		}
		if hash != base.Hash {
			return recordConflict(rel, "remote file was deleted; local changes preserved")
		}
		if goneHere[hash] && before != (fileStat{info.Size(), info.ModTime().UnixNano(), hash}) {
			return forget() // replaced by a file whose old name is deleted on the server soon: this is the last copy, so upload it as new
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !listedNow(rel) {
			// Leave the file and what the list says about it: the next complete run decides.
			if _, ok := listed[rel]; ok {
				held[rel] = true
			}
			return nil
		}
		if err := trashItem(p); err != nil {
			return recordConflict(rel, "remote file was deleted; local file could not be moved to trash: "+err.Error())
		}
		options.logf("move to trash %s", rel)
		return forget()
	}
	for index, base := range baseEntries {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if options.activity != nil {
			options.activity(fmt.Sprintf("Checking sync history · %d of %d", index+1, len(baseEntries)))
		}
		if _, ok := remote[base.Path]; ok || isHeld(base.Path) {
			continue
		}
		if excluded, _ := excludedPath(base.Path, rules); excluded {
			// Forget excluded files: if they return later with their local copy gone, old history would read as a deletion.
			if e = deleteBaseline(ctx, db, m.ID, base.Path); e != nil {
				return "", e
			}
			delete(baselineByPath, base.Path)
			continue
		}
		if err := problem(base.Path, syncDeletedRemote(base)); err != nil {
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
		limited, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		req, er := http.NewRequestWithContext(limited, "MKCOL", target, nil)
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
			return statusError("MKCOL", target, res)
		}
		options.logf("create directory %s", rel)
		remoteDirs[rel] = true
		return nil
	}

	// Sizes of new files that are not on the server after this run, -1 when unknown.
	notUploaded := map[int64]bool{}
	var newFiles, newDirs []string
	localEntries := 0
	err = filepath.WalkDir(local, func(p string, d os.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		localEntries++
		if options.activity != nil {
			options.activity(fmt.Sprintf("Scanning local folder · %d entries · %d uploaded, %d downloaded", localEntries, uploaded, downloaded))
		}
		if p == local {
			return walkErr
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
		// shortcut: a rename here that changes only the case is not sent to the server; send a MOVE if users miss it.
		if _, ok := remote[rel]; !ok || isHeld(rel) {
			rel = serverName(rel)
		}
		if _, ok := remote[rel]; ok && d.Type().IsRegular() {
			return nil
		}
		if excluded, descend := excludedPath(rel, rules); excluded {
			if d.IsDir() && !descend {
				return filepath.SkipDir
			}
			return nil
		}
		if isHeld(rel) {
			// Nothing in here is uploaded, so a file that was moved here is not on the server under its new name.
			if _, known := baselineByPath[rel]; !known && d.Type().IsRegular() {
				if info, er := d.Info(); er == nil {
					notUploaded[info.Size()] = true
				}
			}
			return nil
		}
		if walkErr != nil {
			// The second call for a folder: its content cannot be listed.
			if er := problem(rel, walkErr); er != nil {
				return er
			}
			return filepath.SkipDir
		}
		if d.IsDir() {
			if !remoteDirs[rel] {
				newDirs = append(newDirs, rel)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return problem(rel, errSpecialFile)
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
	isLocalDir := func(rel string) bool {
		info, err := os.Lstat(filepath.Join(local, filepath.FromSlash(rel)))
		return err == nil && info.IsDir()
	}
	for _, rel := range newDirs {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if isHeld(rel) || !isLocalDir(rel) {
			continue
		}
		if folders[rel] {
			goneRemotely = append(goneRemotely, rel)
			continue
		}
		if err := problem(rel, ensureRemoteDir(rel)); err != nil {
			return "", err
		}
	}
	uploadNew := func(rel, p string, size int64, number int) error {
		if hasSymlinkComponent(local, rel) {
			return errSpecialFile
		}
		target, err := childURL(root, rel)
		if err != nil {
			return err
		}
		if err := ensureRemoteDir(path.Dir(rel)); err != nil {
			return err
		}
		options.logf("upload %s", rel)
		etag, sent, err := upload(ctx, client, a, pwd, target, p, "*", options.transfer("Uploading", rel, number, len(newFiles), size))
		if errors.Is(err, errPrecondition) {
			return recordConflict(rel, "remote file already exists")
		}
		if err != nil {
			return err
		}
		uploaded++
		return transferred(rel, etag, sent)
	}
	for index, rel := range newFiles {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		p := filepath.Join(local, filepath.FromSlash(rel))
		size, done := int64(-1), uploaded
		info, err := os.Lstat(p)
		if err == nil {
			size = info.Size()
			if !isHeld(rel) {
				err = uploadNew(rel, p, size, index+1)
			}
		}
		if uploaded == done {
			notUploaded[size] = true
		}
		if err := problem(rel, err); err != nil {
			return "", err
		}
	}
	// A local change that is held back is not on the server either.
	onlyHere := map[string]bool{}
	for rel := range held {
		if st, ok := stats[rel]; ok && st.hash != baselineByPath[rel].Hash {
			onlyHere[st.hash] = true
		}
	}
	// Deletions come last: a file that only moved is on the server under its new name by now.
	waiting := 0
	deleteRemoteFile := func(rel string) error {
		st, ok := stats[rel]
		if onlyHere[baselineByPath[rel].Hash] || notUploaded[-1] || notUploaded[st.size] || (!ok && len(notUploaded) > 0) {
			options.logf("keep %s on the server: it may be the old name of a file that is not uploaded yet", rel)
			waiting++
			return nil
		}
		if _, err := os.Lstat(filepath.Join(local, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			return nil // back again; the next run compares it
		}
		options.logf("delete remote %s", rel)
		err := deleteRemote(ctx, client, a, pwd, remote[rel].URL, remote[rel].ETag)
		if errors.Is(err, errPrecondition) {
			return recordConflict(rel, "local file was deleted after the remote version changed; remote file preserved")
		}
		if err != nil {
			return err
		}
		if err := deleteBaseline(ctx, db, m.ID, rel); err != nil {
			return err
		}
		return settled(rel)
	}
	if len(deletions) > 0 && options.missingAction == "" && isEmptyDir(local) {
		return "", errMissingLocal // its disk went away during this run
	}
	for index, rel := range deletions {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if options.activity != nil {
			options.activity(rel + "\n" + fmt.Sprintf("Deleting on the server · %d of %d", index+1, len(deletions)))
		}
		if err := problem(rel, deleteRemoteFile(rel)); err != nil {
			return "", err
		}
	}
	forgetFolder := func(rel string) error {
		delete(folders, rel)
		_, err := db.ExecContext(ctx, "DELETE FROM folders WHERE mapping_id=? AND path=?", m.ID, rel)
		return err
	}
	// deleteRemoteFolder removes a folder that was deleted here, but only while it is empty on the server.
	deleteRemoteFolder := func(rel string) error {
		if _, err := os.Lstat(filepath.Join(local, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			return nil // a download needed it again
		}
		target, err := childURL(root, rel)
		if err != nil {
			return err
		}
		// Look again: the folder may hold excluded or new files. If-Match refuses one that changes after this look.
		inside, etag, err := listFolder(ctx, client, a, pwd, root, ensureSlash(target))
		if err != nil {
			return err
		}
		if len(inside) > 0 || etag == "" {
			return nil
		}
		options.logf("delete remote folder %s", rel)
		if err := deleteRemote(ctx, client, a, pwd, ensureSlash(target), etag); errors.Is(err, errPrecondition) {
			return nil
		} else if err != nil {
			return err
		}
		delete(remoteDirs, rel)
		return forgetFolder(rel)
	}
	for index, rel := range slices.Backward(goneLocally) { // children first
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if options.activity != nil {
			options.activity(rel + "\n" + fmt.Sprintf("Deleting empty folders on the server · %d left", index+1))
		}
		if err := problem(rel, deleteRemoteFolder(rel)); err != nil {
			return "", err
		}
	}
	for _, rel := range slices.Backward(goneRemotely) {
		// Remove fails while something is left inside, and then the folder stays. An upload may have made it again.
		if remoteDirs[rel] || !listedNow(rel) || os.Remove(filepath.Join(local, filepath.FromSlash(rel))) != nil {
			continue
		}
		options.logf("delete local folder %s", rel)
		if err := forgetFolder(rel); err != nil {
			return "", err
		}
	}
	// The run is complete. Remember the folders both sides have now, so the next run can tell a deleted folder from a new one.
	var changes []statement
	for rel := range remoteDirs {
		if excluded, _ := excludedPath(rel, rules); !folders[rel] && !excluded && !isHeld(rel) && isLocalDir(rel) {
			changes = append(changes, statement{SQL: "INSERT OR REPLACE INTO folders(mapping_id,path) VALUES(?,?)", Args: []any{m.ID, rel}})
		}
	}
	for rel := range folders {
		if excluded, _ := excludedPath(rel, rules); excluded || (!remoteDirs[rel] && !isHeld(rel) && !isLocalDir(rel)) {
			changes = append(changes, statement{SQL: "DELETE FROM folders WHERE mapping_id=? AND path=?", Args: []any{m.ID, rel}})
		}
	}
	if len(changes) > 0 {
		if err := transaction(ctx, db, changes); err != nil {
			return "", err
		}
	}
	// A conflict that this run did not find again no longer exists.
	for rel := range listed {
		if isHeld(rel) {
			continue
		}
		if err := settled(rel); err != nil {
			return "", err
		}
	}
	message = fmt.Sprintf("%d files listed · %d downloaded, %d uploaded, %d conflicts", len(remote), downloaded, uploaded, conflicted)
	if waiting > 0 {
		message += fmt.Sprintf(", %d deletions waiting", waiting)
	}
	if notSynced > 0 {
		message += fmt.Sprintf(", %d%s", notSynced, notSyncedSuffix)
	}
	return message, nil
}

// errPrecondition means the server's version is no longer the one this run listed.
var errPrecondition = errors.New("it changed on the server during the sync")

// errSpecialFile is the reason for symbolic links, sockets and devices, and for everything behind a link to a folder.
var errSpecialFile = errors.New("symbolic link or special file")

// notSyncedPrefix starts the reason of a path that could not be synced: there are no two versions to choose from.
const notSyncedPrefix = "not synced: "

// notSyncedSuffix ends the result of a run that left such paths out; the CLI exits non-zero when it sees one.
const notSyncedSuffix = " not synced"

// stopsSync reports errors that concern the whole run instead of one path: the connection, the login, a full disk or a cancel.
func stopsSync(err error) bool {
	var status *statusErr
	if errors.As(err, &status) && (status.code == http.StatusUnauthorized || status.code == http.StatusTooManyRequests) {
		return true
	}
	return isConnectionLoss(err) || certError(err) != nil || diskFull(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// reasonFor names the cause without the path or URL, which the list shows anyway.
func reasonFor(err error) string {
	var status *statusErr
	var file *os.PathError
	var link *os.LinkError
	switch {
	case errors.As(err, &status):
		return "the server answered " + status.status
	case errors.As(err, &file):
		return file.Err.Error()
	case errors.As(err, &link):
		return link.Err.Error()
	}
	return err.Error()
}

// badName says why a computer running goos cannot store rel, or returns "".
func badName(goos, rel string) string {
	if strings.ContainsAny(rel, "\\\x00") {
		return "the name contains a backslash or a zero byte"
	}
	if goos != "windows" {
		return ""
	}
	for part := range strings.SplitSeq(rel, "/") {
		// Windows drops a dot or space at the end, so two names would share one file.
		if strings.ContainsAny(part, `<>:"|?*`) || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return "Windows does not allow this name"
		}
	}
	return ""
}

// errSameName is the reason for a name that this disk cannot tell from another one on the server.
var errSameName = errors.New("it differs from another name on the server only in upper and lower case, and this disk can store only one of them")

// foldName gives the same key to names that a disk may take for one: they differ in case, or in the Unicode form of letters like "é".
func foldName(rel string) string {
	if strings.IndexFunc(rel, func(r rune) bool { return r >= utf8.RuneSelf }) < 0 {
		return strings.ToLower(rel) // the same result, only faster
	}
	return norm.NFC.String(cases.Fold().String(rel))
}

// sameEntry reports whether this disk takes two names for one file or folder, as most Macs and Windows do with "Foo.txt" and "foo.txt".
// shortcut: hard links count as one file too; compare with the folder's listing if names that differ only in case are ever hard links.
func sameEntry(root, a, b string) bool {
	x, errX := os.Lstat(filepath.Join(root, filepath.FromSlash(a)))
	y, errY := os.Lstat(filepath.Join(root, filepath.FromSlash(b)))
	if errX == nil || errY == nil {
		return errX == nil && errY == nil && os.SameFile(x, y)
	}
	// Neither is there, so an empty file has to show it. It depends on the disk, not on the system.
	probe := func(rel string) string { return filepath.Join(root, tempPrefix+strings.ReplaceAll(rel, "/", "_")) }
	f, err := os.OpenFile(probe(a), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false
	}
	f.Close()
	defer os.Remove(probe(a))
	_, err = os.Lstat(probe(b))
	return err == nil
}

// isEmptyDir also reports true for a folder it cannot read.
func isEmptyDir(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return true
	}
	defer f.Close()
	names, _ := f.Readdirnames(1)
	return len(names) == 0
}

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
		entries, _, err := listFolder(ctx, davClient, account, pwd, target, target)
		if err != nil {
			return nil, err
		}
		names := []string{}
		for _, r := range entries {
			if r.Dir && !strings.Contains(r.Rel, "/") && strings.TrimSpace(r.Rel) == r.Rel {
				names = append(names, r.Rel)
			}
		}
		slices.Sort(names)
		return slices.Compact(names), nil
	}
	return nil, errors.New("account does not exist")
}

// listWorkers bounds concurrent depth-one PROPFIND requests during a recursive listing.
const listWorkers = 4

// downloadWorkers files of at most smallDownload bytes download at once, larger ones and those of unknown size one by one.
// Small files mostly wait for answers, large ones for bandwidth, and a weak connection that drops would lose four
// half-finished large files at once, so that no run would get further.
const downloadWorkers = 4

var smallDownload int64 = 8 << 20 // a variable so tests can use small files

// pendingDownload is a file that the run has decided to download to path, over what before describes.
type pendingDownload struct {
	rel, path string
	r         remoteFile
	before    fileSnap
}

// requestTimeout stops one stalled directory listing, or another request without a file, from blocking the whole run.
const requestTimeout = 3 * time.Minute

func listBatch(ctx context.Context, c *http.Client, a Account, pwd []byte, root string, batch []remoteFile) ([][]remoteFile, []error) {
	results := make([][]remoteFile, len(batch))
	errs := make([]error, len(batch))
	var wg sync.WaitGroup
	for i, folder := range batch {
		wg.Add(1)
		go func(i int, target string) {
			defer wg.Done()
			results[i], _, errs[i] = listFolder(ctx, c, a, pwd, root, target)
		}(i, ensureSlash(folder.URL))
	}
	wg.Wait()
	return results, errs
}

// listFolder returns what is directly inside the folder at target, with paths relative to root, and the folder's own ETag.
// A failed or missing entry makes the whole list an error: what a list leaves out would look deleted.
func listFolder(ctx context.Context, c *http.Client, a Account, pwd []byte, root, target string) ([]remoteFile, string, error) {
	rows, err := propfind(ctx, c, a, pwd, target, "1")
	if err != nil {
		return nil, "", err
	}
	base, err := url.Parse(root)
	if err != nil {
		return nil, "", err
	}
	current, err := url.Parse(target)
	if err != nil {
		return nil, "", err
	}
	entries := make([]remoteFile, 0, len(rows))
	etag, sawSelf := "", false
	for _, r := range rows {
		prop, ok := r.prop()
		if !ok {
			return nil, "", fmt.Errorf("incomplete listing of %s: no usable properties for %q (%s)", target, r.Href, strings.TrimSpace(r.Status))
		}
		item, err := current.Parse(r.Href)
		if err != nil {
			return nil, "", err
		}
		isDir := prop.Resource.Collection != nil
		if sameURL(item, current) {
			if !isDir {
				return nil, "", fmt.Errorf("remote path is no longer a folder: %s", target)
			}
			etag, sawSelf = prop.ETag, true
			continue
		}
		rel, err := relativeURL(base, item)
		if err != nil {
			return nil, "", err
		}
		size, err := strconv.ParseInt(strings.TrimSpace(prop.Length), 10, 64)
		if err != nil || size < 0 {
			size = -1
		}
		entries = append(entries, remoteFile{item.String(), rel, prop.ETag, isDir, size, strings.Join(prop.Checksums, " ")})
	}
	if !sawSelf {
		return nil, "", fmt.Errorf("incomplete listing of %s: server did not describe the folder itself", target)
	}
	return entries, etag, nil
}

func propfind(ctx context.Context, c *http.Client, a Account, pwd []byte, target, depth string) ([]davResponse, error) {
	body := `<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:prop>` +
		`<d:getetag/><d:resourcetype/><d:getcontentlength/><oc:checksums/></d:prop></d:propfind>`
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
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
	return decodeMultistatus(netReader{res.Body, target})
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

// fetchRemote writes the file's bytes to dst and returns the date the server has for it, zero when it sends none.
func fetchRemote(parent context.Context, c *http.Client, a Account, pwd []byte, remote, etag string, dst io.Writer, progress func(int64, int64, bool)) (time.Time, error) {
	ctx, touch, done := stallGuard(parent)
	defer done()
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, remote, nil)
	if e != nil {
		return time.Time{}, e
	}
	req.SetBasicAuth(a.Username, string(pwd))
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	res, e := c.Do(req)
	if e != nil {
		return time.Time{}, stalled(e, parent, ctx)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusPreconditionFailed {
		return time.Time{}, errPrecondition
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return time.Time{}, statusError("GET", remote, res)
	}
	reader := &progressReader{r: netReader{res.Body, remote}, total: res.ContentLength, cb: progress, touch: func() { touch(stallTimeout) }}
	_, e = io.Copy(dst, reader)
	if progress != nil {
		progress(reader.n, reader.total, true)
	}
	modified, _ := http.ParseTime(res.Header.Get("Last-Modified"))
	return modified, stalled(e, parent, ctx)
}

// tempPrefix marks the client's own partial downloads. Sync never uploads or downloads such names.
const tempPrefix = ".gfsync-"

func isTempName(rel string) bool {
	return strings.HasPrefix(path.Base(filepath.ToSlash(rel)), tempPrefix)
}

// errLocalChanged means the local file changed while it uploaded or while its replacement downloaded.
var errLocalChanged = errors.New("local file changed during the transfer")

// fileSnap records what a destination looked like when the sync decided to replace it.
type fileSnap struct {
	exists bool
	size   int64
	mtime  int64
}

// fileStat is a file's hash and the size and time it had then. While both still match, the hash is still right.
type fileStat struct {
	size  int64
	mtime int64
	hash  string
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

// renameMu lets one download at a time check and replace its file: a disk may take two names for one file that foldName keeps apart.
var renameMu sync.Mutex

// download fetches into a temp file and renames it over local. When before is set, the rename
// happens only if local still matches it; otherwise the temp file is dropped and errLocalChanged
// returned, leaving both versions intact (local on disk, remote on the server).
// The file gets the server's date and keeps the permissions of the file it replaces.
// It returns the hash of the bytes received.
func download(ctx context.Context, c *http.Client, a Account, pwd []byte, remote, local, etag string, before *fileSnap, progress func(int64, int64, bool)) (fileStat, error) {
	if e := os.MkdirAll(filepath.Dir(local), 0700); e != nil {
		return fileStat{}, e
	}
	f, e := os.CreateTemp(filepath.Dir(local), tempPrefix+"*")
	if e != nil {
		return fileStat{}, e
	}
	name := f.Name()
	defer os.Remove(name)
	digest := sha256.New()
	modified, e := fetchRemote(ctx, c, a, pwd, remote, etag, io.MultiWriter(f, digest), progress)
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return fileStat{}, e
	}
	if ce != nil {
		return fileStat{}, ce
	}
	if ctx.Err() != nil {
		return fileStat{}, ctx.Err()
	}
	// Best effort: a file system that keeps no dates or permissions still gets the content.
	if !modified.IsZero() {
		_ = os.Chtimes(name, time.Time{}, modified)
	}
	if replaced, err := os.Stat(local); err == nil {
		_ = os.Chmod(name, replaced.Mode().Perm())
	}
	info, e := os.Stat(name)
	if e != nil {
		return fileStat{}, e
	}
	renameMu.Lock()
	defer renameMu.Unlock()
	if before != nil {
		now, err := snapOf(local)
		if err != nil {
			return fileStat{}, err
		}
		if now != *before {
			return fileStat{}, errLocalChanged
		}
	}
	// shortcut: a write landing between this check and the rename is still lost; close it with a cross-process lock plus renameat2(RENAME_NOREPLACE) if that ever matters.
	return fileStat{info.Size(), info.ModTime().UnixNano(), hex.EncodeToString(digest.Sum(nil))}, os.Rename(name, local)
}

// upload sends the file and returns the ETag from the PUT response and the hash of the bytes sent.
// Both describe exactly the version the server stored, so the baseline cannot name another writer's version.
func upload(parent context.Context, c *http.Client, a Account, pwd []byte, remote, local, etag string, progress func(int64, int64, bool)) (string, fileStat, error) {
	f, e := os.Open(local)
	if e != nil {
		return "", fileStat{}, e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return "", fileStat{}, e
	}
	ctx, touch, done := stallGuard(parent)
	defer done()
	digest := sha256.New()
	// Only the announced size: what another program appends meanwhile goes with the next sync.
	reader := &progressReader{r: io.TeeReader(io.LimitReader(f, info.Size()), digest), total: info.Size(), cb: progress, short: errLocalChanged}
	reader.touch = func() {
		limit := stallTimeout
		if reader.n >= info.Size() {
			// All sent, but the server may still check and copy the file. Allow for a slow disk: 4 MiB per second.
			limit += time.Duration(info.Size()>>22) * time.Second
		}
		touch(limit)
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPut, remote, io.NopCloser(reader))
	if e != nil {
		return "", fileStat{}, e
	}
	req.SetBasicAuth(a.Username, string(pwd))
	req.ContentLength = info.Size()
	if modified := info.ModTime().Unix(); modified > 0 {
		req.Header.Set("X-OC-MTime", strconv.FormatInt(modified, 10))
	}
	if etag == "*" {
		req.Header.Set("If-None-Match", "*")
	} else if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	res, e := c.Do(req)
	if e != nil {
		// A file that cannot be read or that got shorter also breaks the request, but the connection is fine.
		var unreadable *os.PathError
		if errors.As(e, &unreadable) {
			return "", fileStat{}, unreadable
		}
		if errors.Is(e, errLocalChanged) {
			return "", fileStat{}, errLocalChanged
		}
		return "", fileStat{}, stalled(e, parent, ctx)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusPreconditionFailed {
		return "", fileStat{}, errPrecondition
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", fileStat{}, statusError("PUT", remote, res)
	}
	if reader.n != info.Size() {
		return "", fileStat{}, errLocalChanged
	}
	if progress != nil {
		progress(reader.n, reader.total, true)
	}
	newETag := res.Header.Get("ETag")
	if newETag == "" {
		// shortcut: a server that omits the PUT ETag gets a separate HEAD, which can name another writer's version; upgrade by requiring the header.
		if newETag, e = head(ctx, c, a, pwd, remote); e != nil {
			return "", fileStat{}, e
		}
	}
	return newETag, fileStat{info.Size(), info.ModTime().UnixNano(), hex.EncodeToString(digest.Sum(nil))}, nil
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
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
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
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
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
		return "", statusError("HEAD", target, res)
	}
	return res.Header.Get("ETag"), nil
}
func saveBaseline(ctx context.Context, db *sql.DB, id, rel, etag, h string) error {
	_, e := db.ExecContext(ctx, "INSERT OR REPLACE INTO baseline(mapping_id,path,etag,hash) VALUES(?,?,?,?)", id, rel, etag, h)
	return e
}

// saveTransfer stores what a transfer left on both sides: the baseline, and the hash so that the next run need not read the file.
func saveTransfer(ctx context.Context, db *sql.DB, id, rel, etag string, st fileStat) error {
	return transaction(ctx, db, []statement{
		{SQL: "INSERT OR REPLACE INTO baseline(mapping_id,path,etag,hash) VALUES(?,?,?,?)", Args: []any{id, rel, etag, st.hash}},
		{SQL: "INSERT OR REPLACE INTO filestat(mapping_id,path,size,mtime,hash) VALUES(?,?,?,?,?)", Args: []any{id, rel, st.size, st.mtime, st.hash}},
	})
}

func loadFileStats(ctx context.Context, db *sql.DB, id string) (map[string]fileStat, error) {
	rows, err := queryRows(ctx, db, "SELECT path,size,mtime,hash FROM filestat WHERE mapping_id=?", id)
	out := make(map[string]fileStat, len(rows))
	for _, r := range rows {
		out[r[0].(string)] = fileStat{r[1].(int64), r[2].(int64), r[3].(string)}
	}
	return out, err
}

// listedConflict is a conflict of an earlier run with the two versions it describes.
type listedConflict struct{ reason, etag, hash string }

func loadConflicts(ctx context.Context, db *sql.DB, id string) (map[string]listedConflict, error) {
	rows, err := queryRows(ctx, db, `SELECT c.path,c.reason,COALESCE(v.etag,''),COALESCE(v.hash,'') FROM conflicts c
 LEFT JOIN conflict_versions v ON v.mapping_id=c.mapping_id AND v.path=c.path WHERE c.mapping_id=?`, id)
	out := make(map[string]listedConflict, len(rows))
	for _, r := range rows {
		out[r[0].(string)] = listedConflict{r[1].(string), r[2].(string), r[3].(string)}
	}
	return out, err
}

// loadFolders returns the folders that both sides had after the last complete run.
func loadFolders(ctx context.Context, db *sql.DB, id string) (map[string]bool, error) {
	rows, err := queryRows(ctx, db, "SELECT path FROM folders WHERE mapping_id=?", id)
	out := make(map[string]bool, len(rows))
	for _, r := range rows {
		out[r[0].(string)] = true
	}
	return out, err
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
func recordConflictAt(ctx context.Context, db *sql.DB, id, rel, reason, etag, hash string) error {
	return transaction(ctx, db, []statement{
		{SQL: "INSERT OR REPLACE INTO conflicts(mapping_id,path,reason) VALUES(?,?,?)", Args: []any{id, rel, reason}},
		{SQL: "INSERT OR REPLACE INTO conflict_versions(mapping_id,path,etag,hash) VALUES(?,?,?,?)", Args: []any{id, rel, etag, hash}},
	})
}

// cachedHash returns the file's hash, reusing the stored one while size and mtime are unchanged.
// shortcut: trusts size+mtime, so a same-size rewrite within the same mtime tick is missed; upgrade to rehash on any stat change if that ever matters.
func cachedHash(ctx context.Context, db *sql.DB, stats map[string]fileStat, id, rel, p string) (string, error) {
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	mtime := info.ModTime().UnixNano()
	if st, ok := stats[rel]; ok && st.size == info.Size() && st.mtime == mtime {
		return st.hash, nil
	}
	h, err := fileHash(ctx, p)
	if err != nil {
		return "", err
	}
	stats[rel] = fileStat{info.Size(), mtime, h}
	_, err = db.ExecContext(ctx, "INSERT OR REPLACE INTO filestat(mapping_id,path,size,mtime,hash) VALUES(?,?,?,?,?)", id, rel, info.Size(), mtime, h)
	return h, err
}

func fileHash(ctx context.Context, p string) (string, error) { return fileSum(ctx, p, sha256.New()) }

func fileSum(ctx context.Context, p string, h hash.Hash) (string, error) {
	f, e := os.Open(p)
	if e != nil {
		return "", e
	}
	defer f.Close()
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

// listedMatch compares the local file with what the listing says about the server file, without a download.
// local is the hash of the file and the size it had then. known is false when the listing cannot answer.
func listedMatch(ctx context.Context, p string, local fileStat, r remoteFile) (equal, known bool, err error) {
	if r.Size >= 0 && r.Size != local.size {
		return false, true, nil
	}
	if sum := listedSum(r.Checksum, "SHA256", sha256.Size); sum != "" {
		return sum == local.hash, true, nil
	}
	if sum := listedSum(r.Checksum, "SHA1", sha1.Size); sum != "" {
		own, err := fileSum(ctx, p, sha1.New())
		return own == sum, true, err
	}
	return false, false, nil // MD5 and ADLER32 are too weak to decide that two files are equal
}

// listedSum returns the checksum called name in a text like "SHA1:ab… MD5:cd…", or "" without a well-formed one.
func listedSum(text, name string, size int) string {
	for _, field := range strings.Fields(text) {
		kind, value, _ := strings.Cut(field, ":")
		if sum, err := hex.DecodeString(value); err == nil && len(sum) == size && strings.EqualFold(kind, name) {
			return strings.ToLower(value)
		}
	}
	return ""
}

// storedListing is the content of one server folder as an earlier run listed it, with the ETag its parent's list showed then.
type storedListing struct{ etag, entries string }

// listedEntry is one entry of a storedListing. The URL follows from the name.
type listedEntry struct {
	Name     string `json:"n"`
	ETag     string `json:"e,omitempty"`
	Dir      bool   `json:"d,omitempty"`
	Size     int64  `json:"s"`
	Checksum string `json:"c,omitempty"`
}

// encodeEntries packs the list of the folder rel. ok is false for a list that would not come back unchanged.
func encodeEntries(rel string, entries []remoteFile) (string, bool) {
	list := make([]listedEntry, len(entries))
	for i, r := range entries {
		// JSON would change a name that is not UTF-8.
		if path.Dir(r.Rel) != rel || !utf8.ValidString(r.Rel) {
			return "", false
		}
		list[i] = listedEntry{path.Base(r.Rel), r.ETag, r.Dir, r.Size, r.Checksum}
	}
	// The same folder has to give the same text in any order, or each run would store it again.
	slices.SortFunc(list, func(a, b listedEntry) int { return strings.Compare(a.Name, b.Name) })
	data, err := json.Marshal(list)
	return string(data), err == nil
}

// storedEntries rebuilds what listFolder returned for the folder rel. ok is false when the text cannot be used.
func storedEntries(root, rel, text string) ([]remoteFile, bool) {
	var list []listedEntry
	if json.Unmarshal([]byte(text), &list) != nil {
		return nil, false
	}
	out := make([]remoteFile, len(list))
	for i, l := range list {
		name := rel + "/" + l.Name
		target, err := childURL(root, name)
		if err != nil {
			return nil, false
		}
		if l.Dir {
			target += "/"
		}
		out[i] = remoteFile{target, name, l.ETag, l.Dir, l.Size, l.Checksum}
	}
	return out, true
}

func loadListings(ctx context.Context, db *sql.DB, id string) (map[string]storedListing, error) {
	rows, err := queryRows(ctx, db, "SELECT path,etag,entries FROM listings WHERE mapping_id=?", id)
	out := make(map[string]storedListing, len(rows))
	for _, r := range rows {
		out[r[0].(string)] = storedListing{r[1].(string), r[2].(string)}
	}
	return out, err
}

// saveListings replaces the stored folder lists with found, and writes only what differs.
func saveListings(ctx context.Context, db *sql.DB, id string, stored, found map[string]storedListing) error {
	var changes []statement
	for rel, l := range found {
		if stored[rel] != l {
			changes = append(changes, statement{SQL: "INSERT OR REPLACE INTO listings(mapping_id,path,etag,entries) VALUES(?,?,?,?)", Args: []any{id, rel, l.etag, l.entries}})
		}
	}
	for rel := range stored {
		if _, ok := found[rel]; !ok {
			changes = append(changes, statement{SQL: "DELETE FROM listings WHERE mapping_id=? AND path=?", Args: []any{id, rel}})
		}
	}
	if len(changes) == 0 {
		return nil
	}
	return transaction(ctx, db, changes)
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
func relativeURL(root, item *url.URL) (string, error) {
	if !strings.EqualFold(root.Scheme, item.Scheme) || !strings.EqualFold(root.Host, item.Host) {
		return "", fmt.Errorf("server returned a URL outside the configured server: %s", item)
	}
	rel, ok := strings.CutPrefix(item.Path, strings.TrimSuffix(root.Path, "/")+"/")
	if !ok {
		return "", fmt.Errorf("server returned path outside remote root: %s", item)
	}
	rel = strings.TrimSuffix(rel, "/")
	for part := range strings.SplitSeq(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid remote path %q", rel)
		}
	}
	return rel, nil
}
func sameURL(a, b *url.URL) bool {
	return a.Host == b.Host && strings.TrimSuffix(a.Path, "/") == strings.TrimSuffix(b.Path, "/")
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
