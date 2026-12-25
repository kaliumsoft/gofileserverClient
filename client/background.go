package client

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
)

type mappingWatch struct {
	ctx    context.Context
	cancel context.CancelFunc
	read   *atomic.Int64 // files and folders read so far; -1 once the watcher is ready or has failed
	known  *atomic.Int64 // files and folders that the last syncs left there; 0 when not known
}

// progress says how far a watcher is that still reads its folder, and "" for the others.
func (w mappingWatch) progress() string {
	n := w.read.Load()
	if n < 0 {
		return ""
	}
	count := fmt.Sprint(n)
	// Excluded files are read but not known, so there can be more than expected.
	if known := w.known.Load(); known >= n {
		count = fmt.Sprintf("%d of about %d", n, known)
	}
	return "Reading the local folder to watch it for changes · " + count + " files and folders"
}

// knownEntries counts the files and folders in the sync history of a folder. It is only for display, so 0 stands for an error too.
func knownEntries(ctx context.Context, id string) (n int64) {
	db, err := openMappingDB(ctx, id)
	if err != nil {
		return 0
	}
	defer db.Close()
	if err := db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM baseline WHERE mapping_id=?)+(SELECT COUNT(*) FROM folders WHERE mapping_id=?)", id, id).Scan(&n); err != nil {
		return 0
	}
	return n
}

func startBackgroundSync() {
	desktop.background.Lock()
	if desktop.background.ctx != nil {
		desktop.background.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	desktop.background.ctx = ctx
	desktop.background.Unlock()
	desktop.Lock()
	desktop.base = ctx // also cancels runs that are started after quit began
	desktop.Unlock()
	mygo.App.OnQuit(func() { quitSync(cancel) })
	mygo.Network.OnChanged(func(status mygo.NetworkStatus) {
		if !status.Online {
			emitSyncUpdate(SyncUpdate{State: "offline", Message: "Offline; changes will reconcile after reconnect"})
			return
		}
		go reconcileAll(ctx)
	})
	// Always check each folder: the server probe decides reachability, not the OS network flag.
	go reconcileAll(ctx)
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				watchAllMappings()
				reconcileAll(ctx)
			}
		}
	}()
}

// quitSync cancels runs but keeps folders as they are, so they resume on next start.
func quitSync(cancel context.CancelFunc) {
	cancel()
	stopRunning("")
	if left := desktop.wait(quitWait); left > 0 {
		log.Printf("quit did not wait for %d sync runs", left)
	}
}

// stopped also covers a nil ctx: background sync never started, as in the CLI.
func stopped(ctx context.Context) bool { return ctx == nil || ctx.Err() != nil }

func watchAllMappings() {
	desktop.background.Lock()
	ctx := desktop.background.ctx
	desktop.background.Unlock()
	if stopped(ctx) {
		return
	}
	ms, err := mappings(ctx)
	if err != nil {
		return
	}
	for _, m := range ms {
		startMappingWatch(ctx, m)
	}
}

func watchMappingByID(id string) {
	desktop.background.Lock()
	ctx := desktop.background.ctx
	desktop.background.Unlock()
	if stopped(ctx) {
		return
	}
	ms, err := mappings(ctx)
	if err != nil {
		return
	}
	for _, m := range ms {
		if m.ID == id {
			startMappingWatch(ctx, m)
			return
		}
	}
}

// watchFiles is a variable so tests can make it slow.
var watchFiles = mygo.WatchFiles

func startMappingWatch(ctx context.Context, m Mapping) {
	if m.Paused || m.Error != "" {
		return
	}
	desktop.background.Lock()
	// Checked under the lock: a removal marks the folder first and stops the watch after.
	if _, gone := removing.Load(m.ID); gone || desktop.background.watching[m.ID].cancel != nil {
		desktop.background.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	if desktop.background.watching == nil {
		desktop.background.watching = map[string]mappingWatch{}
	}
	watch := mappingWatch{ctx, cancel, new(atomic.Int64), new(atomic.Int64)}
	desktop.background.watching[m.ID] = watch
	desktop.background.Unlock()
	if err := os.MkdirAll(m.Local, 0700); err != nil {
		stopCurrentWatch(m.ID, ctx)
		emitSyncUpdate(SyncUpdate{m.ID, "error", "Local folder watch failed: " + err.Error()})
		return
	}
	var last time.Time
	options := mygo.FileWatchOptions{
		Recursive: true,
		Debounce:  750 * time.Millisecond,
		// The default of 8192 is for systems that need a handle per file; Linux, Windows and macOS do not.
		// shortcut: about 200 bytes of memory per file, and above this number only the hourly check runs; upgrade to HintsOnly.
		MaxEntries: 1 << 20,
		// Asked about everything the watcher finds, so it can count too.
		Ignore: func(p string, _ bool) bool {
			if ctx.Err() != nil {
				return true // stopped: skip the rest
			}
			if watch.read.Load() >= 0 {
				watch.read.Add(1)
				if time.Since(last) >= 500*time.Millisecond {
					last = time.Now()
					emitSyncUpdate(SyncUpdate{m.ID, "watching", watch.progress()})
				}
			}
			return isTempName(p) // the sync's own partial downloads must not wake it again
		},
	}
	// In the background: the watcher reads the whole folder before it is ready, which takes minutes for a big one.
	go func() {
		defer stopCurrentWatch(m.ID, ctx)
		watch.known.Store(knownEntries(ctx, m.ID))
		w, err := watchFiles(ctx, m.Local, options)
		if err != nil && ctx.Err() == nil {
			options.Poll = true
			options.PollInterval = 30 * time.Second
			watch.read.Store(0)
			w, err = watchFiles(ctx, m.Local, options)
		}
		watch.read.Store(-1)
		if err != nil {
			if ctx.Err() == nil {
				emitSyncUpdate(SyncUpdate{m.ID, "watch-error", "Local watcher unavailable; hourly checks remain active: " + err.Error()})
			}
			return
		}
		defer w.Close()
		// Quick: a local change needs no new list of unchanged server folders.
		quickSync := func() {
			if _, err := desktop.enqueueChoice(ctx, m.ID, "", true); err != nil && ctx.Err() == nil {
				emitSyncUpdate(SyncUpdate{m.ID, "error", err.Error()})
			}
		}
		quickSync() // for what changed after a sync looked and before the watcher was ready
		for {
			events, err := w.Next(ctx)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					emitSyncUpdate(SyncUpdate{m.ID, "watch-error", "Local watcher stopped; hourly checks remain active: " + err.Error()})
				}
				return
			}
			if len(events) > 0 {
				quickSync()
			}
		}
	}()
}

// stopWatch ends the automatic syncs of a folder: its watch and its pending retry.
func stopWatch(id string) {
	clearBackoff(id)
	stopCurrentWatch(id, nil)
}

func stopCurrentWatch(id string, ctx context.Context) {
	desktop.background.Lock()
	defer desktop.background.Unlock()
	watch := desktop.background.watching[id]
	if watch.cancel != nil && (ctx == nil || watch.ctx == ctx) {
		watch.cancel()
		delete(desktop.background.watching, id)
	}
}

func syncMappingByID(id string) {
	desktop.background.Lock()
	ctx := desktop.background.ctx
	desktop.background.Unlock()
	if stopped(ctx) {
		return
	}
	if _, err := desktop.enqueue(ctx, id); err != nil {
		emitSyncUpdate(SyncUpdate{id, "error", err.Error()})
	}
}

func reconcileAll(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	// Show idle folders as checking until their sync starts. Never replace queued, running or ignored states.
	if ms, err := mappings(ctx); err == nil {
		desktop.Lock()
		for _, m := range ms {
			if _, known := desktop.status[m.ID]; !m.Paused && !known {
				desktop.status[m.ID] = SyncUpdate{m.ID, "checking", "Queued. Checking server " + serverHost(m.Remote) + " and local folder…"}
			}
		}
		desktop.Unlock()
	}
	watchAllMappings()
	_, err := desktop.enqueue(ctx, "")
	if err != nil {
		emitSyncUpdate(SyncUpdate{State: "error", Message: err.Error()})
		return
	}
}

// serverHost returns the host part of a remote WebDAV URL, for status messages.
func serverHost(remote string) string {
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		return u.Host
	}
	return remote
}
