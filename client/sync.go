package client

import (
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo"
	"gofileserverclient/exclusions"
	"gofileserverclient/filelock"
	"gofileserverclient/storage"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

var mappingLocks sync.Map

type syncOptions struct {
	mappingID string
	verbose   bool
	progress  bool
	output    io.Writer

	activity      func(string)
	missingAction string
	finished      *int  // counts finished transfers, so a retry can tell a slow link from a dead one
	quick         bool  // only local files changed: unchanged server folders are not listed again
	changed       *bool // set when the run transferred or deleted something, also one that then failed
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

func emitSyncUpdate(update SyncUpdate) {
	_ = SyncUpdates.Broadcast(update)
	if update.State != "progress" && update.State != "watching" { // too frequent; the tray's ticker shows it
		signalTray()
	}
}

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
	s := &syncRun{
		m: m, a: a, options: options, local: local, root: root, rules: rules,
		client: client, pwd: pwd, db: db, decisions: decisions,
		remote: map[string]remoteFile{}, remoteDirs: map[string]bool{}, held: map[string]bool{}, fresh: map[string]bool{},
	}
	if options.changed != nil {
		defer func() { *options.changed = s.downloaded+s.uploaded+s.deleted+s.otherChanges > 0 }()
	}
	if err := s.loadState(ctx); err != nil {
		return "", err
	}
	if err := s.listRemote(ctx); err != nil {
		return "", err
	}
	if err := s.applyMissingChoice(ctx); err != nil {
		return "", err
	}
	dirs, files := s.indexNames()
	goneLocally, err := s.prepareFolders(ctx, dirs)
	if err != nil {
		return "", err
	}
	deletions, downloads, err := s.compareRemote(ctx, files)
	if err != nil {
		return "", err
	}
	if err := s.downloadFiles(ctx, downloads); err != nil {
		return "", err
	}
	if err := s.applyRemoteDeletions(ctx, deletions); err != nil {
		return "", err
	}
	newFiles, newDirs, notUploaded, err := s.scanLocal(ctx)
	if err != nil {
		return "", err
	}
	goneRemotely, err := s.uploadNewLocal(ctx, newDirs, newFiles, notUploaded)
	if err != nil {
		return "", err
	}
	waiting, err := s.deleteRemoteFiles(ctx, deletions, notUploaded)
	if err != nil {
		return "", err
	}
	if err := s.deleteFolders(ctx, goneLocally, goneRemotely); err != nil {
		return "", err
	}
	if err := s.recordOutcome(ctx); err != nil {
		return "", err
	}
	message = fmt.Sprintf("%d files listed · %d downloaded, %d uploaded, %d deleted, %d conflicts", len(s.remote), s.downloaded, s.uploaded, s.deleted, s.conflicted)
	if waiting > 0 {
		message += fmt.Sprintf(", %d deletions waiting", waiting)
	}
	if s.notSynced > 0 {
		message += fmt.Sprintf(", %d%s", s.notSynced, notSyncedSuffix)
	}
	return message, nil
}

// syncRun is the state of one run of one mapping, passed between the phases of syncMappingWithOptions.
// The caller holds the locks and owns db and pwd.
type syncRun struct {
	m         Mapping
	a         Account
	options   syncOptions
	local     string
	root      string
	rules     []string
	client    *http.Client
	pwd       []byte
	db        *sql.DB
	decisions map[string]decision

	baseEntries    []baselineEntry
	baselineByPath map[string]baselineEntry
	stats          map[string]fileStat
	listed         map[string]listedConflict
	folders        map[string]bool

	remote     map[string]remoteFile
	remoteDirs map[string]bool
	fresh      map[string]bool     // for each folder seen: whether the server listed it in this run
	spellings  map[string][]string // the server names that share one place on a disk that ignores case

	// held has the paths this run listed as a conflict or as not synced. Nothing at or below them is touched.
	held                                        map[string]bool
	downloaded, uploaded, conflicted, notSynced int
	deleted                                     int // files deleted on either side
	otherChanges                                int // folder deletions and applied conflict choices, on either side
}

// loadState reads what earlier runs left in the mapping database.
func (s *syncRun) loadState(ctx context.Context) error {
	var e error
	s.baseEntries, e = baselineEntries(ctx, s.db, s.m.ID)
	if e != nil {
		return e
	}
	s.baselineByPath = make(map[string]baselineEntry, len(s.baseEntries))
	for _, entry := range s.baseEntries {
		s.baselineByPath[entry.Path] = entry
	}
	// Read once: a query per file makes every check of a big folder slow.
	s.stats, e = loadFileStats(ctx, s.db, s.m.ID)
	if e != nil {
		return e
	}
	s.listed, e = loadConflicts(ctx, s.db, s.m.ID)
	if e != nil {
		return e
	}
	s.folders, e = loadFolders(ctx, s.db, s.m.ID)
	if e != nil {
		return e
	}
	if s.options.activity != nil {
		s.options.activity(fmt.Sprintf("Local folder ready. %d files in sync history. Listing remote files…", len(s.baseEntries)))
	}
	return nil
}

func (s *syncRun) isHeld(rel string) bool {
	for ; rel != "."; rel = path.Dir(rel) {
		if s.held[rel] {
			return true
		}
	}
	return false
}

// Every conflict in this run records the server and local versions it describes, so a later decision can be checked against them.
func (s *syncRun) recordConflict(ctx context.Context, rel, reason string) error {
	hash := ""
	p := filepath.Join(s.local, filepath.FromSlash(rel))
	if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() {
		if hash, err = cachedHash(ctx, s.db, s.stats, s.m.ID, rel, p); err != nil {
			return err
		}
	}
	s.options.logf("conflict %s: %s", rel, reason)
	s.held[rel] = true
	s.conflicted++
	return recordConflictAt(ctx, s.db, s.m.ID, rel, reason, s.remote[rel].ETag, hash)
}

// problem keeps one path from ending the run: it is listed with its cause, and everything else goes on.
func (s *syncRun) problem(ctx context.Context, rel string, err error) error {
	if err == nil || stopsSync(err) {
		return err
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil // went away since it was listed; the next run sees that
	}
	s.options.logf("not synced %s: %v", rel, err)
	s.held[rel] = true
	s.notSynced++
	return recordConflictAt(ctx, s.db, s.m.ID, rel, notSyncedPrefix+reasonFor(err), "", "")
}

// settled takes a path off the list of conflicts, together with a choice made for it.
// It and transferred also save after a pause: the file is already in place.
func (s *syncRun) settled(ctx context.Context, rel string) error {
	if _, ok := s.listed[rel]; !ok {
		return nil
	}
	delete(s.listed, rel)
	forgetResolution(s.m.ID, rel)
	return clearConflict(context.WithoutCancel(ctx), s.db, s.m.ID, rel)
}

// transferred stores a finished transfer, so neither a retry nor the next run repeats it.
func (s *syncRun) transferred(ctx context.Context, rel, etag string, st fileStat) error {
	if s.options.finished != nil {
		*s.options.finished++
	}
	if err := saveTransfer(context.WithoutCancel(ctx), s.db, s.m.ID, rel, etag, st); err != nil {
		return err
	}
	return s.settled(ctx, rel)
}

// listRemote walks the server tree into remote and remoteDirs. It saves the folder lists as it goes, for the next quick run
// and for a full run that continues this one if it is interrupted.
func (s *syncRun) listRemote(ctx context.Context) (err error) {
	foldersListed := 0
	previous := -1
	errCount := s.db.QueryRowContext(ctx, "SELECT value FROM state WHERE key='listed_files'").Scan(&previous)
	if errCount != nil && !errors.Is(errCount, sql.ErrNoRows) {
		return errCount
	}
	var lastList time.Time
	listing := func() {
		if time.Since(lastList) < 250*time.Millisecond {
			return
		}
		lastList = time.Now()
		text := fmt.Sprintf("%s · %d folders scanned", listingProgress(len(s.remote), previous), foldersListed)
		if s.options.activity != nil {
			s.options.activity(text)
		}
		if s.options.progress && s.options.output != nil {
			fmt.Fprintf(s.options.output, "\r%s · %s", s.m.RemoteLabel, text)
		}
	}
	// A quick run, and a full one that continues an interrupted one, take a folder with an unchanged ETag from the list of an
	// earlier run instead of asking the server.
	reuse := s.options.quick
	if !reuse {
		if reuse, err = startListing(ctx, s.db, s.m.ID); err != nil {
			return err
		}
	}
	stored := map[string]storedListing{} // what the database has
	if reuse {
		if stored, err = loadListings(ctx, s.db, s.m.ID); err != nil {
			return err
		}
	}
	found := map[string]storedListing{}   // the lists to keep
	unsaved := map[string]storedListing{} // those of them that the database does not have yet
	saved := time.Now()
	save := func() error {
		// Not canceled with the run: what was listed stays listed.
		if err := saveListings(context.WithoutCancel(ctx), s.db, s.m.ID, nil, unsaved); err != nil {
			return err
		}
		maps.Copy(stored, unsaved)
		clear(unsaved)
		saved = time.Now()
		return nil
	}
	defer func() {
		if e := save(); e != nil {
			err = errors.Join(err, e)
		}
	}()
	queue := []remoteFile{{URL: s.root}}
	// accept takes the entries of one folder, from the server or from an earlier run.
	accept := func(entries []remoteFile) error {
		for _, r := range entries {
			if isTempName(r.Rel) {
				continue
			}
			if excluded, descend := exclusions.Match(r.Rel, s.rules); excluded && !(r.Dir && descend) {
				continue
			}
			if reason := badName(runtime.GOOS, r.Rel); reason != "" {
				if err := s.problem(ctx, r.Rel, errors.New(reason)); err != nil {
					return err
				}
				continue
			}
			if r.Dir {
				s.remoteDirs[r.Rel] = true
				queue = append(queue, r)
			} else {
				s.remote[r.Rel] = r
			}
		}
		return nil
	}

	// The workers only ask the server: everything else stays on this goroutine.
	ask, answers, stop := listPool(ctx, s.client, s.a, s.pwd, s.root)
	defer stop()
	asked := 0
	for len(queue) > 0 || asked > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		listing()
		if len(queue) > 0 && asked < listWorkers {
			current := queue[0]
			queue = queue[1:]
			// Folders from an earlier run need no request. The root is always listed: it has no ETag here.
			if l, ok := stored[current.Rel]; ok && current.ETag != "" && l.etag == current.ETag {
				if entries, ok := storedEntries(s.root, current.Rel, l.entries); ok {
					found[current.Rel], s.fresh[current.Rel] = l, false
					foldersListed++
					if err := accept(entries); err != nil {
						return err
					}
					continue
				}
			}
			ask <- current
			asked++
			continue
		}
		answer := <-answers
		asked--
		// A request that failed because the run was canceled says nothing about its folder.
		if err := ctx.Err(); err != nil {
			return err
		}
		current := answer.folder
		foldersListed++
		s.fresh[current.Rel] = answer.err == nil
		if answer.err != nil {
			if current.Rel == "" {
				return answer.err
			}
			// Without its list, nothing in this folder may look deleted.
			if err := s.problem(ctx, current.Rel, answer.err); err != nil {
				return err
			}
			continue
		}
		// current.ETag is the one from the list of the parent. The folder's own answer has a different one.
		if current.ETag != "" {
			if entries, ok := encodeEntries(current.Rel, answer.entries); ok {
				l := storedListing{current.ETag, entries}
				found[current.Rel] = l
				if stored[current.Rel] != l {
					unsaved[current.Rel] = l
				}
			}
		}
		if err := accept(answer.entries); err != nil {
			return err
		}
		if len(unsaved) >= listingSaveFolders || time.Since(saved) >= listingSaveEvery {
			if err := save(); err != nil {
				return err
			}
		}
	}
	// The listing is complete: stale lists go, and the next full run starts over.
	var done []storage.Statement
	if !s.options.quick {
		done = []storage.Statement{{SQL: "DELETE FROM state WHERE key='listing_started'"}}
	}
	if err := saveListings(ctx, s.db, s.m.ID, stored, found, done...); err != nil {
		return err
	}
	clear(unsaved)
	if _, err := s.db.ExecContext(ctx, "INSERT OR REPLACE INTO state(key,value) VALUES('listed_files',?)", len(s.remote)); err != nil {
		return err
	}
	if s.options.progress && s.options.output != nil {
		fmt.Fprintf(s.options.output, "\r%s · Listed %d remote files\n", s.m.RemoteLabel, len(s.remote))
	}
	return nil
}

// applyMissingChoice stops a run whose synced files are all gone, unless the user chose what to do.
func (s *syncRun) applyMissingChoice(ctx context.Context) error {
	missing, err := missingLocal(ctx, s.local, s.baselineByPath, s.remote)
	if err != nil {
		return err
	}
	if missing && s.options.missingAction == "" {
		return errMissingLocal
	}
	if s.options.missingAction != "" && !missing {
		return errors.New("folder changed since the prompt; sync again to review")
	}
	if missing && s.options.missingAction == "download" {
		// Forget only the missing files being restored. A canceled restore must never
		// turn the remaining downloads into remote deletions on the next run.
		var reset []storage.Statement
		for rel := range s.remote {
			if _, known := s.baselineByPath[rel]; known {
				reset = append(reset, storage.Statement{SQL: "DELETE FROM baseline WHERE mapping_id=? AND path=?", Args: []any{s.m.ID, rel}})
				delete(s.baselineByPath, rel)
			}
		}
		if err := storage.Transaction(ctx, s.db, reset); err != nil {
			return err
		}
	} else if missing && s.options.missingAction != "remove" {
		return errMissingLocal
	}
	// An empty sync folder is more often a disk that is not mounted than folders deleted on purpose, so they come back.
	if s.options.missingAction == "download" || (s.options.missingAction == "" && isEmptyDir(s.local)) {
		if _, err := s.db.ExecContext(ctx, "DELETE FROM folders WHERE mapping_id=?", s.m.ID); err != nil {
			return err
		}
		clear(s.folders)
	}
	return nil
}

// indexNames sorts the server's folders and files and notes which names share a place on this disk.
func (s *syncRun) indexNames() (dirs, files []string) {
	dirs, files = slices.Sorted(maps.Keys(s.remoteDirs)), slices.Sorted(maps.Keys(s.remote)) // parents first
	s.spellings = map[string][]string{}
	for _, rel := range slices.Concat(dirs, files) {
		key := foldName(rel)
		s.spellings[key] = append(s.spellings[key], rel)
	}
	return dirs, files
}

// owner returns the name on the server that has the place of rel on this disk. A disk that ignores case has one place for
// "Foo.txt" and "foo.txt": it belongs to the one with a sync history, else to the first.
func (s *syncRun) owner(rel string) string {
	found := ""
	for _, name := range s.spellings[foldName(rel)] {
		if path.Dir(name) != path.Dir(rel) || (name != rel && !sameEntry(s.local, name, rel)) {
			continue
		}
		if _, synced := s.baselineByPath[name]; synced || s.folders[name] {
			return name
		}
		found = cmp.Or(found, name)
	}
	return cmp.Or(found, rel)
}

// serverName returns how the server writes a path that this disk may write in other upper and lower case.
func (s *syncRun) serverName(rel string) string {
	if dir := path.Dir(rel); dir != "." {
		rel = path.Join(s.serverName(dir), path.Base(rel))
	}
	return s.owner(rel)
}

// listedNow reports whether a path that is not in the lists is really gone: the nearest folder above it that this run saw
// was listed by the server just now. A list from an earlier run may be old, so it never takes a local file or folder away.
func (s *syncRun) listedNow(rel string) bool {
	for dir := path.Dir(s.serverName(rel)); dir != "."; dir = path.Dir(dir) {
		if now, seen := s.fresh[dir]; seen {
			return now
		}
	}
	return true // the root
}

// A name without a place on this disk loses its history, or it would look deleted here once the other one is gone.
func (s *syncRun) noPlace(ctx context.Context, rel string) error {
	if err := forgetHistory(ctx, s.m.ID, []string{rel}); err != nil {
		return err
	}
	return errSameName
}

// prepareFolders makes the server's folders here, and returns those that were deleted here.
// A folder both sides had after the last run and only one side has now was deleted there.
func (s *syncRun) prepareFolders(ctx context.Context, dirs []string) (goneLocally []string, err error) {
	prepareFolder := func(rel string) error {
		dir := filepath.Join(s.local, filepath.FromSlash(rel))
		if !within(s.local, dir) || hasSymlinkComponent(s.local, rel) {
			return errSpecialFile
		}
		if s.owner(rel) != rel {
			return s.noPlace(ctx, rel)
		}
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) && s.folders[rel] {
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
			return nil, ctx.Err()
		}
		if excluded, _ := exclusions.Match(rel, s.rules); excluded || s.isHeld(rel) {
			continue
		}
		if err := s.problem(ctx, rel, prepareFolder(rel)); err != nil {
			return nil, err
		}
	}
	return goneLocally, nil
}

// comparison is a file that is here and on the server. compare reads it on its own goroutine; compareRemote then decides
// what to do on the calling one.
type comparison struct {
	pendingDownload
	number    int
	old       baselineEntry
	differs   string         // the reason when both sides turn out to differ
	listed    listedConflict // the conflict an earlier run listed, if any
	confirmed bool           // the server listed the path in this run
	stat      fileStat       // from the cache; compare replaces it when the file changed
	equal     bool
	err       error
	done      chan struct{}
}

func (c *comparison) remoteChanged() bool { return c.old.ETag == "" || c.r.ETag != c.old.ETag }

// reviewed reports whether an earlier run compared exactly these two versions. Other reasons are recorded without a comparison.
func (c *comparison) reviewed() bool {
	return c.listed.reason == c.differs && c.listed.etag != "" && c.listed.etag == c.r.ETag && c.listed.hash == c.stat.hash
}

// compare hashes the local file and, when both sides changed, finds out whether they hold the same bytes.
// It writes nothing and touches no state of the run, so several can work at once.
func (s *syncRun) compare(ctx context.Context, c *comparison, progress func() func(int64, int64, bool)) error {
	st, err := currentHash(ctx, c.path, c.stat)
	if err != nil {
		return err
	}
	c.stat = st
	if st.hash == c.old.Hash || !c.remoteChanged() || c.reviewed() {
		return nil
	}
	// Without history, or after a lost reply, both sides can hold the same bytes. Compare before asking.
	equal, known, err := listedMatch(ctx, c.path, st, c.r)
	if err != nil {
		return err
	}
	if now, err := snapOf(c.path); err != nil {
		return err
	} else if now != c.before {
		return errLocalChanged
	}
	// "Equal" sets a new baseline, so a list from an earlier run is not enough for it: the server has to confirm.
	if !known || (equal && !c.confirmed) {
		digest := sha256.New()
		if _, err := fetchRemote(ctx, s.client, s.a, s.pwd, c.r.URL, c.r.ETag, digest, progress()); err != nil {
			return err
		}
		equal = st.hash == hex.EncodeToString(digest.Sum(nil))
	}
	c.equal = equal
	return nil
}

// compareRemote settles every file the server has, and returns the remote deletions and downloads that are left to do.
// The files that are here too are read, and compared, a few at once like downloads. Their results are used in order.
func (s *syncRun) compareRemote(ctx context.Context, files []string) (deletions []string, downloads []pendingDownload, err error) {
	// startFile does what needs no reading of the file. It returns the comparison to run, or nil when the file is settled.
	// A plain download is only listed, for downloadAll.
	startFile := func(rel string, r remoteFile) (*comparison, error) {
		p := filepath.Join(s.local, filepath.FromSlash(rel))
		if !within(s.local, p) || hasSymlinkComponent(s.local, rel) {
			return nil, errSpecialFile
		}
		if s.owner(rel) != rel {
			return nil, s.noPlace(ctx, rel)
		}
		old := s.baselineByPath[rel]
		info, statErr := os.Lstat(p)
		exists := statErr == nil
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return nil, statErr
		}
		before := fileSnap{}
		if exists {
			if info.IsDir() {
				return nil, errors.New("a local folder has the same name as this file")
			}
			if !info.Mode().IsRegular() {
				return nil, errSpecialFile
			}
			before = fileSnap{true, info.Size(), info.ModTime().UnixNano()}
		}
		differs := "both sides changed"
		if old.Hash == "" {
			differs = "local file already exists"
		}
		if d, ok := s.decisions[rel]; ok {
			err := applyResolution(ctx, s.db, s.client, s.a, s.pwd, s.m.ID, rel, r, p, d, s.options)
			if err == nil {
				s.otherChanges++
			}
			if err != nil && stopsSync(err) {
				return nil, err // the choice waits for the next run
			}
			forgetResolution(s.m.ID, rel)
			if err == nil {
				return nil, s.settled(ctx, rel)
			}
			if !errors.Is(err, errReviewOutdated) {
				return nil, s.recordConflict(ctx, rel, "choice not applied: "+reasonFor(err))
			}
			// After a lost reply the server already has the chosen version, so both sides are compared again.
			differs = "choice not applied: " + err.Error()
		}
		if !exists {
			if old.ETag == "" {
				downloads = append(downloads, pendingDownload{rel, p, r, before})
			} else if r.ETag != old.ETag {
				return nil, s.recordConflict(ctx, rel, "local file was deleted after the remote version changed; remote file preserved")
			} else {
				deletions = append(deletions, rel)
			}
			return nil, nil
		}
		return &comparison{
			pendingDownload: pendingDownload{rel, p, r, before}, old: old, differs: differs,
			listed: s.listed[rel], confirmed: s.listedNow(rel), stat: s.stats[rel], done: make(chan struct{}),
		}, nil
	}
	// finishFile acts on what compare found.
	finishFile := func(c *comparison) error {
		if c.err != nil {
			return c.err
		}
		rel, hash := c.rel, c.stat.hash
		localChanged, remoteChanged := hash != c.old.Hash, c.remoteChanged()
		switch {
		case localChanged && remoteChanged:
			if c.reviewed() {
				s.held[rel] = true
				s.conflicted++
				return nil
			}
			if c.equal {
				if err := saveBaseline(ctx, s.db, s.m.ID, rel, c.r.ETag, hash); err != nil {
					return err
				}
				return s.settled(ctx, rel)
			}
			return s.recordConflict(ctx, rel, c.differs)
		case localChanged:
			s.options.logf("upload %s", rel)
			etag, sent, err := upload(ctx, s.client, s.a, s.pwd, c.r.URL, c.path, c.old.ETag, hash, s.options.transfer("Uploading", rel, c.number, len(s.remote), c.before.size))
			if errors.Is(err, errPrecondition) {
				return s.recordConflict(ctx, rel, "remote changed during upload")
			}
			if err != nil {
				return err
			}
			s.uploaded++
			// sent.hash is of the bytes sent, so an edit made during upload shows up as a local change next sync.
			return s.transferred(ctx, rel, etag, sent)
		case !remoteChanged:
			return s.settled(ctx, rel)
		}
		downloads = append(downloads, c.pendingDownload)
		return nil
	}

	// The status line belongs to the comparison this goroutine waits for; shown is its number, 0 while it does other work.
	var status sync.Mutex
	shown, number := 0, 0
	show := func(n int) {
		status.Lock()
		defer status.Unlock()
		shown = n
	}
	announce := func(rel string, n int) {
		if s.options.activity != nil {
			s.options.activity(rel + "\n" + fmt.Sprintf("Checking remote file %d of %d", n, len(s.remote)))
		}
	}
	// progressOf returns the maker of the progress callback for one download. It runs on the comparing goroutine.
	progressOf := func(rel string, n int) func() func(int64, int64, bool) {
		return func() func(int64, int64, bool) {
			status.Lock()
			defer status.Unlock()
			options := s.options
			if options.activity != nil {
				options.activity = func(text string) {
					if shown == n {
						s.options.activity(text)
					}
				}
			}
			report := options.transfer("Comparing", rel, n, len(s.remote), -1)
			if report == nil {
				return nil
			}
			return func(current, total int64, done bool) {
				status.Lock()
				defer status.Unlock()
				if shown == n {
					report(current, total, done)
				}
			}
		}
	}
	// compareAll works off a list. It returns the first error that ends the run, and never before every comparison has ended.
	compareAll := func(list []string, workers int) error {
		workCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var stop error
		stopRun := func(err error) {
			if err != nil && stop == nil {
				stop = err
				cancel()
			}
		}
		var running []*comparison // oldest first, at most workers
		for {
			for len(running) < workers && len(list) > 0 && stop == nil && ctx.Err() == nil {
				rel := list[0]
				list = list[1:]
				number++
				if len(running) == 0 {
					announce(rel, number)
				}
				if s.isHeld(rel) {
					continue
				}
				c, err := startFile(rel, s.remote[rel])
				if c == nil {
					stopRun(s.problem(ctx, rel, err))
					continue
				}
				c.number = number
				running = append(running, c)
				progress := progressOf(rel, c.number)
				go func() {
					defer close(c.done)
					c.err = s.compare(workCtx, c, progress)
				}()
			}
			if len(running) == 0 {
				break
			}
			c := running[0]
			running = running[1:]
			announce(c.rel, c.number)
			show(c.number)
			<-c.done
			show(0)
			// A hash that was read is kept also when the run stops, so the next one need not read the file again.
			err := storeHash(context.WithoutCancel(ctx), s.db, s.stats, s.m.ID, c.rel, c.stat)
			// After a stop or a pause, an error only says that the work was cut off. The next run takes the file up again.
			if stop != nil || ctx.Err() != nil {
				continue
			}
			if err == nil {
				err = finishFile(c)
			}
			stopRun(s.problem(ctx, c.rel, err))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return stop
	}
	var small, large []string
	for _, rel := range files {
		if size := s.remote[rel].Size; size >= 0 && size <= smallDownload {
			small = append(small, rel)
		} else {
			large = append(large, rel)
		}
	}
	if err := compareAll(small, downloadWorkers); err != nil {
		return nil, nil, err
	}
	if err := compareAll(large, 1); err != nil {
		return nil, nil, err
	}
	// Small files went first; the later steps go by name.
	slices.Sort(deletions)
	slices.SortFunc(downloads, func(a, b pendingDownload) int { return strings.Compare(a.rel, b.rel) })
	return deletions, downloads, nil
}

// downloadFiles fetches the listed files: the small ones a few at once, then the large ones one by one.
func (s *syncRun) downloadFiles(ctx context.Context, downloads []pendingDownload) error {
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
				if hasSymlinkComponent(s.local, d.rel) {
					stopRun(s.problem(ctx, d.rel, errSpecialFile))
					continue
				}
				number := started
				running = append(running, number)
				// transfer announces the file at once, which only the oldest may do.
				shown, announcing := s.options, true
				if s.options.activity != nil {
					shown.activity = func(text string) {
						if !announcing || running[0] == number {
							s.options.activity(text)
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
						if running[0] == number || (done && s.options.output != nil) {
							report(current, total, done)
						}
					}
				}
				s.options.logf("download %s", d.rel)
				active++
				go func() {
					received, err := download(workCtx, s.client, s.a, s.pwd, d.r.URL, d.path, d.r.ETag, &d.before, progress)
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
				err = s.recordConflict(ctx, done.rel, "local file changed while the remote version downloaded; both kept")
			case err == nil:
				s.downloaded++
				err = s.transferred(ctx, done.rel, done.r.ETag, done.received)
			}
			stopRun(s.problem(ctx, done.rel, err))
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
		return err
	}
	if err := downloadAll(large, 1); err != nil {
		return err
	}
	return nil
}

// applyRemoteDeletions goes through the sync history for files that the server no longer has.
func (s *syncRun) applyRemoteDeletions(ctx context.Context, deletions []string) error {
	// Content of the files that are gone here and will be deleted on the server.
	goneHere := map[string]bool{}
	for _, rel := range deletions {
		goneHere[s.baselineByPath[rel].Hash] = true
	}
	// syncDeletedRemote handles one file of the sync history that the server no longer has.
	syncDeletedRemote := func(base baselineEntry) error {
		rel := base.Path
		p := filepath.Join(s.local, filepath.FromSlash(rel))
		// An ancestor symlink would redirect Lstat and trash outside the sync folder.
		if dir := path.Dir(rel); !within(s.local, p) || (dir != "." && hasSymlinkComponent(s.local, dir)) {
			return errSpecialFile
		}
		forget := func() error {
			if err := deleteBaseline(ctx, s.db, s.m.ID, rel); err != nil {
				return err
			}
			delete(s.baselineByPath, rel)
			return s.settled(ctx, rel)
		}
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || (err == nil && !info.Mode().IsRegular()) {
			return forget() // gone on both sides; whatever has the name now is new
		}
		if err != nil {
			return err
		}
		if _, renamed := s.remote[s.serverName(rel)]; renamed {
			return forget() // only its case changed on the server, so this file is the one compared above
		}
		if d, ok := s.decisions[rel]; ok {
			forgetResolution(s.m.ID, rel)
			match, err := d.matchesReview(ctx, "", p)
			if err != nil {
				return err
			}
			if !match {
				return s.recordConflict(ctx, rel, "choice not applied: changed since you reviewed it; review again")
			}
			if d.action == resolveKeepRemote {
				// The server deletion wins: trash the local copy.
				if err := trashItem(p); err != nil {
					return s.recordConflict(ctx, rel, "local file could not be moved to trash: "+err.Error())
				}
				s.deleted++
				s.options.logf("move to trash %s", rel)
			} else {
				s.options.logf("resolve %s: upload local as new file", rel)
			}
			// Keep local and keep both forget the history; the upload pass sends the file as new.
			return forget()
		}
		before := s.stats[rel]
		hash, err := cachedHash(ctx, s.db, s.stats, s.m.ID, rel, p)
		if err != nil {
			return err
		}
		if hash != base.Hash {
			return s.recordConflict(ctx, rel, "remote file was deleted; local changes preserved")
		}
		if goneHere[hash] && before != (fileStat{info.Size(), info.ModTime().UnixNano(), hash}) {
			return forget() // replaced by a file whose old name is deleted on the server soon: this is the last copy, so upload it as new
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !s.listedNow(rel) {
			// Leave the file and what the list says about it: the next complete run decides.
			if _, ok := s.listed[rel]; ok {
				s.held[rel] = true
			}
			return nil
		}
		if err := trashItem(p); err != nil {
			return s.recordConflict(ctx, rel, "remote file was deleted; local file could not be moved to trash: "+err.Error())
		}
		s.deleted++
		s.options.logf("move to trash %s", rel)
		return forget()
	}
	for index, base := range s.baseEntries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.options.activity != nil {
			s.options.activity(fmt.Sprintf("Checking sync history · %d of %d", index+1, len(s.baseEntries)))
		}
		if _, ok := s.remote[base.Path]; ok || s.isHeld(base.Path) {
			continue
		}
		if excluded, _ := exclusions.Match(base.Path, s.rules); excluded {
			// Forget excluded files: if they return later with their local copy gone, old history would read as a deletion.
			if e := deleteBaseline(ctx, s.db, s.m.ID, base.Path); e != nil {
				return e
			}
			delete(s.baselineByPath, base.Path)
			continue
		}
		if err := s.problem(ctx, base.Path, syncDeletedRemote(base)); err != nil {
			return err
		}
	}
	return nil
}

// scanLocal walks the sync folder for what the server does not have. notUploaded has the sizes of new files that are
// not on the server after this run, -1 when unknown; uploadNewLocal adds to it.
func (s *syncRun) scanLocal(ctx context.Context) (newFiles, newDirs []string, notUploaded map[int64]bool, err error) {
	notUploaded = map[int64]bool{}
	localEntries := 0
	err = filepath.WalkDir(s.local, func(p string, d os.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		localEntries++
		if s.options.activity != nil {
			s.options.activity(fmt.Sprintf("Scanning local folder · %d entries · %d uploaded, %d downloaded", localEntries, s.uploaded, s.downloaded))
		}
		if p == s.local {
			return walkErr
		}
		rel, er := filepath.Rel(s.local, p)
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
		if _, ok := s.remote[rel]; !ok || s.isHeld(rel) {
			rel = s.serverName(rel)
		}
		if _, ok := s.remote[rel]; ok && d.Type().IsRegular() {
			return nil
		}
		if excluded, descend := exclusions.Match(rel, s.rules); excluded {
			if d.IsDir() && !descend {
				return filepath.SkipDir
			}
			return nil
		}
		if s.isHeld(rel) {
			// Nothing in here is uploaded, so a file that was moved here is not on the server under its new name.
			if _, known := s.baselineByPath[rel]; !known && d.Type().IsRegular() {
				if info, er := d.Info(); er == nil {
					notUploaded[info.Size()] = true
				}
			}
			return nil
		}
		if walkErr != nil {
			// The second call for a folder: its content cannot be listed.
			if er := s.problem(ctx, rel, walkErr); er != nil {
				return er
			}
			return filepath.SkipDir
		}
		if d.IsDir() {
			if !s.remoteDirs[rel] {
				newDirs = append(newDirs, rel)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return s.problem(ctx, rel, errSpecialFile)
		}
		if _, known := s.baselineByPath[rel]; known {
			// The history pass above already trashed it or recorded its conflict, once, with its own reason.
			return nil
		}
		newFiles = append(newFiles, rel)
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return newFiles, newDirs, notUploaded, nil
}

func (s *syncRun) isLocalDir(rel string) bool {
	info, err := os.Lstat(filepath.Join(s.local, filepath.FromSlash(rel)))
	return err == nil && info.IsDir()
}

// uploadNewLocal sends new folders and files, and returns the folders that were deleted on the server.
// It runs only after the remote tree has been completely listed.
func (s *syncRun) uploadNewLocal(ctx context.Context, newDirs, newFiles []string, notUploaded map[int64]bool) (goneRemotely []string, err error) {
	// An included child may need parents that were skipped by an exclusion.
	var ensureRemoteDir func(string) error
	ensureRemoteDir = func(rel string) error {
		if rel == "." || s.remoteDirs[rel] {
			return nil
		}
		if err := ensureRemoteDir(path.Dir(rel)); err != nil {
			return err
		}
		target, er := childURL(s.root, rel)
		if er != nil {
			return er
		}
		limited, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		req, er := http.NewRequestWithContext(limited, "MKCOL", target, nil)
		if er != nil {
			return er
		}
		req.SetBasicAuth(s.a.Username, string(s.pwd))
		res, er := s.client.Do(req)
		if er != nil {
			return er
		}
		res.Body.Close()
		if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusMethodNotAllowed {
			return statusError("MKCOL", target, res)
		}
		s.options.logf("create directory %s", rel)
		s.remoteDirs[rel] = true
		return nil
	}
	for _, rel := range newDirs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if s.isHeld(rel) || !s.isLocalDir(rel) {
			continue
		}
		if s.folders[rel] {
			goneRemotely = append(goneRemotely, rel)
			continue
		}
		if err := s.problem(ctx, rel, ensureRemoteDir(rel)); err != nil {
			return nil, err
		}
	}
	uploadNew := func(rel, p string, size int64, number int) error {
		if hasSymlinkComponent(s.local, rel) {
			return errSpecialFile
		}
		target, err := childURL(s.root, rel)
		if err != nil {
			return err
		}
		if err := ensureRemoteDir(path.Dir(rel)); err != nil {
			return err
		}
		s.options.logf("upload %s", rel)
		if s.options.activity != nil {
			s.options.activity(rel + "\n" + fmt.Sprintf("Reading before upload · %d of %d files", number, len(newFiles)))
		}
		hash, err := cachedHash(ctx, s.db, s.stats, s.m.ID, rel, p) // sent along, so it is needed before the upload
		if err != nil {
			return err
		}
		etag, sent, err := upload(ctx, s.client, s.a, s.pwd, target, p, "*", hash, s.options.transfer("Uploading", rel, number, len(newFiles), size))
		if errors.Is(err, errPrecondition) {
			return s.recordConflict(ctx, rel, "remote file already exists")
		}
		if err != nil {
			return err
		}
		s.uploaded++
		return s.transferred(ctx, rel, etag, sent)
	}
	for index, rel := range newFiles {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		p := filepath.Join(s.local, filepath.FromSlash(rel))
		size, done := int64(-1), s.uploaded
		info, err := os.Lstat(p)
		if err == nil {
			size = info.Size()
			if !s.isHeld(rel) {
				err = uploadNew(rel, p, size, index+1)
			}
		}
		if s.uploaded == done {
			notUploaded[size] = true
		}
		if err := s.problem(ctx, rel, err); err != nil {
			return nil, err
		}
	}
	return goneRemotely, nil
}

// deleteRemoteFiles removes from the server what was deleted here, and counts what has to wait.
func (s *syncRun) deleteRemoteFiles(ctx context.Context, deletions []string, notUploaded map[int64]bool) (waiting int, err error) {
	// A local change that is held back is not on the server either.
	onlyHere := map[string]bool{}
	for rel := range s.held {
		if st, ok := s.stats[rel]; ok && st.hash != s.baselineByPath[rel].Hash {
			onlyHere[st.hash] = true
		}
	}
	// Deletions come last: a file that only moved is on the server under its new name by now.
	deleteRemoteFile := func(rel string) error {
		st, ok := s.stats[rel]
		if onlyHere[s.baselineByPath[rel].Hash] || notUploaded[-1] || notUploaded[st.size] || (!ok && len(notUploaded) > 0) {
			s.options.logf("keep %s on the server: it may be the old name of a file that is not uploaded yet", rel)
			waiting++
			return nil
		}
		if _, err := os.Lstat(filepath.Join(s.local, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			return nil // back again; the next run compares it
		}
		s.options.logf("delete remote %s", rel)
		err := deleteRemote(ctx, s.client, s.a, s.pwd, s.remote[rel].URL, s.remote[rel].ETag)
		if errors.Is(err, errPrecondition) {
			return s.recordConflict(ctx, rel, "local file was deleted after the remote version changed; remote file preserved")
		}
		if err != nil {
			return err
		}
		s.deleted++
		if err := deleteBaseline(ctx, s.db, s.m.ID, rel); err != nil {
			return err
		}
		return s.settled(ctx, rel)
	}
	if len(deletions) > 0 && s.options.missingAction == "" && isEmptyDir(s.local) {
		return 0, errMissingLocal // its disk went away during this run
	}
	for index, rel := range deletions {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if s.options.activity != nil {
			s.options.activity(rel + "\n" + fmt.Sprintf("Deleting on the server · %d of %d", index+1, len(deletions)))
		}
		if err := s.problem(ctx, rel, deleteRemoteFile(rel)); err != nil {
			return 0, err
		}
	}
	return waiting, nil
}

// deleteFolders carries folder deletions over to the other side.
func (s *syncRun) deleteFolders(ctx context.Context, goneLocally, goneRemotely []string) error {
	forgetFolder := func(rel string) error {
		delete(s.folders, rel)
		_, err := s.db.ExecContext(ctx, "DELETE FROM folders WHERE mapping_id=? AND path=?", s.m.ID, rel)
		return err
	}
	// deleteRemoteFolder removes a folder that was deleted here, but only while it is empty on the server.
	deleteRemoteFolder := func(rel string) error {
		if _, err := os.Lstat(filepath.Join(s.local, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			return nil // a download needed it again
		}
		target, err := childURL(s.root, rel)
		if err != nil {
			return err
		}
		// Look again: the folder may hold excluded or new files. If-Match refuses one that changes after this look.
		inside, etag, err := listFolder(ctx, s.client, s.a, s.pwd, s.root, ensureSlash(target))
		if err != nil {
			return err
		}
		if len(inside) > 0 || etag == "" {
			return nil
		}
		s.options.logf("delete remote folder %s", rel)
		if err := deleteRemote(ctx, s.client, s.a, s.pwd, ensureSlash(target), etag); errors.Is(err, errPrecondition) {
			return nil
		} else if err != nil {
			return err
		}
		s.otherChanges++
		delete(s.remoteDirs, rel)
		return forgetFolder(rel)
	}
	for index, rel := range slices.Backward(goneLocally) { // children first
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.options.activity != nil {
			s.options.activity(rel + "\n" + fmt.Sprintf("Deleting empty folders on the server · %d left", index+1))
		}
		if err := s.problem(ctx, rel, deleteRemoteFolder(rel)); err != nil {
			return err
		}
	}
	for _, rel := range slices.Backward(goneRemotely) {
		// Remove fails while something is left inside, and then the folder stays. An upload may have made it again.
		if s.remoteDirs[rel] || !s.listedNow(rel) || os.Remove(filepath.Join(s.local, filepath.FromSlash(rel))) != nil {
			continue
		}
		s.otherChanges++
		s.options.logf("delete local folder %s", rel)
		if err := forgetFolder(rel); err != nil {
			return err
		}
	}
	return nil
}

// recordOutcome saves the folders both sides have now and drops the conflicts that are gone.
func (s *syncRun) recordOutcome(ctx context.Context) error {
	// The run is complete. Remember the folders both sides have now, so the next run can tell a deleted folder from a new one.
	var changes []storage.Statement
	for rel := range s.remoteDirs {
		if excluded, _ := exclusions.Match(rel, s.rules); !s.folders[rel] && !excluded && !s.isHeld(rel) && s.isLocalDir(rel) {
			changes = append(changes, storage.Statement{SQL: "INSERT OR REPLACE INTO folders(mapping_id,path) VALUES(?,?)", Args: []any{s.m.ID, rel}})
		}
	}
	for rel := range s.folders {
		if excluded, _ := exclusions.Match(rel, s.rules); excluded || (!s.remoteDirs[rel] && !s.isHeld(rel) && !s.isLocalDir(rel)) {
			changes = append(changes, storage.Statement{SQL: "DELETE FROM folders WHERE mapping_id=? AND path=?", Args: []any{s.m.ID, rel}})
		}
	}
	if len(changes) > 0 {
		if err := storage.Transaction(ctx, s.db, changes); err != nil {
			return err
		}
	}
	// A conflict that this run did not find again no longer exists.
	for rel := range s.listed {
		if s.isHeld(rel) {
			continue
		}
		if err := s.settled(ctx, rel); err != nil {
			return err
		}
	}
	return nil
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
	return isConnectionLoss(err) || certError(err) != nil || filelock.DiskFull(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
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
	f.Close() // nothing was written; closed first because Windows cannot remove an open file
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

func saveBaseline(ctx context.Context, db *sql.DB, id, rel, etag, h string) error {
	_, e := db.ExecContext(ctx, "INSERT OR REPLACE INTO baseline(mapping_id,path,etag,hash) VALUES(?,?,?,?)", id, rel, etag, h)
	return e
}

// saveTransfer stores what a transfer left on both sides: the baseline, and the hash so that the next run need not read the file.
func saveTransfer(ctx context.Context, db *sql.DB, id, rel, etag string, st fileStat) error {
	return storage.Transaction(ctx, db, []storage.Statement{
		{SQL: "INSERT OR REPLACE INTO baseline(mapping_id,path,etag,hash) VALUES(?,?,?,?)", Args: []any{id, rel, etag, st.hash}},
		{SQL: "INSERT OR REPLACE INTO filestat(mapping_id,path,size,mtime,hash) VALUES(?,?,?,?,?)", Args: []any{id, rel, st.size, st.mtime, st.hash}},
	})
}

func loadFileStats(ctx context.Context, db *sql.DB, id string) (map[string]fileStat, error) {
	rows, err := storage.QueryRows(ctx, db, "SELECT path,size,mtime,hash FROM filestat WHERE mapping_id=?", id)
	out := make(map[string]fileStat, len(rows))
	for _, r := range rows {
		out[r[0].(string)] = fileStat{r[1].(int64), r[2].(int64), r[3].(string)}
	}
	return out, err
}

// listedConflict is a conflict of an earlier run with the two versions it describes.
type listedConflict struct{ reason, etag, hash string }

func loadConflicts(ctx context.Context, db *sql.DB, id string) (map[string]listedConflict, error) {
	rows, err := storage.QueryRows(ctx, db, `SELECT c.path,c.reason,COALESCE(v.etag,''),COALESCE(v.hash,'') FROM conflicts c
 LEFT JOIN conflict_versions v ON v.mapping_id=c.mapping_id AND v.path=c.path WHERE c.mapping_id=?`, id)
	out := make(map[string]listedConflict, len(rows))
	for _, r := range rows {
		out[r[0].(string)] = listedConflict{r[1].(string), r[2].(string), r[3].(string)}
	}
	return out, err
}

// loadFolders returns the folders that both sides had after the last complete run.
func loadFolders(ctx context.Context, db *sql.DB, id string) (map[string]bool, error) {
	rows, err := storage.QueryRows(ctx, db, "SELECT path FROM folders WHERE mapping_id=?", id)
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
	if _, err := db.ExecContext(ctx, "DELETE FROM conflicts WHERE mapping_id=? AND path=?", id, rel); err != nil {
		return err
	}
	// A path that fails again after it synced is a new problem, so it is shown again.
	_, err := db.ExecContext(ctx, "DELETE FROM state WHERE key=?", ackPrefix+rel)
	return err
}

// recordConflictAt records a conflict together with the versions the user will review:
// the server ETag and the hash of the local file ("" when absent). A decision applies only
// while both still match.
func recordConflictAt(ctx context.Context, db *sql.DB, id, rel, reason, etag, hash string) error {
	return storage.Transaction(ctx, db, []storage.Statement{
		{SQL: "INSERT OR REPLACE INTO conflicts(mapping_id,path,reason) VALUES(?,?,?)", Args: []any{id, rel, reason}},
		{SQL: "INSERT OR REPLACE INTO conflict_versions(mapping_id,path,etag,hash) VALUES(?,?,?,?)", Args: []any{id, rel, etag, hash}},
		// An acknowledgement of another text is over, also if that text returns later.
		{SQL: "DELETE FROM state WHERE key=? AND value<>?", Args: []any{ackPrefix + rel, reason}},
	})
}

// cachedHash returns the file's hash, reusing the stored one while size and mtime are unchanged.
func cachedHash(ctx context.Context, db *sql.DB, stats map[string]fileStat, id, rel, p string) (string, error) {
	st, err := currentHash(ctx, p, stats[rel])
	if err != nil {
		return "", err
	}
	return st.hash, storeHash(ctx, db, stats, id, rel, st)
}

// currentHash returns known while size and mtime still match the file, else it reads the file.
// shortcut: trusts size+mtime, so a same-size rewrite within the same mtime tick is missed; upgrade to rehash on any stat change if that ever matters.
func currentHash(ctx context.Context, p string, known fileStat) (fileStat, error) {
	info, err := os.Stat(p)
	if err != nil {
		return known, err
	}
	mtime := info.ModTime().UnixNano()
	if known.hash != "" && known.size == info.Size() && known.mtime == mtime {
		return known, nil
	}
	h, err := fileHash(ctx, p)
	if err != nil {
		return known, err
	}
	return fileStat{info.Size(), mtime, h}, nil
}

// storeHash saves what currentHash returned, when it is new.
func storeHash(ctx context.Context, db *sql.DB, stats map[string]fileStat, id, rel string, st fileStat) error {
	if stats[rel] == st {
		return nil
	}
	stats[rel] = st
	_, err := db.ExecContext(ctx, "INSERT OR REPLACE INTO filestat(mapping_id,path,size,mtime,hash) VALUES(?,?,?,?,?)", id, rel, st.size, st.mtime, st.hash)
	return err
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
		n, err := f.Read(buf)
		hashPiece(ctx, h, buf[:n])
		if errors.Is(err, io.EOF) {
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
