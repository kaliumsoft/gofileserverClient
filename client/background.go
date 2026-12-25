package client

import (
	"context"
	"errors"
	"log"
	"net/url"
	"os"
	"time"

	"github.com/egoist/mygo"
)

type mappingWatch struct {
	ctx    context.Context
	cancel context.CancelFunc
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
	desktop.background.watching[m.ID] = mappingWatch{ctx, cancel}
	desktop.background.Unlock()
	if err := os.MkdirAll(m.Local, 0700); err != nil {
		stopCurrentWatch(m.ID, ctx)
		emitSyncUpdate(SyncUpdate{m.ID, "error", "Local folder watch failed: " + err.Error()})
		return
	}
	options := mygo.FileWatchOptions{
		Recursive: true,
		Debounce:  750 * time.Millisecond,
		// The default of 8192 is for systems that need a handle per file; Linux, Windows and macOS do not.
		// shortcut: about 200 bytes of memory per file, and above this number only the hourly check runs; upgrade to HintsOnly.
		MaxEntries: 1 << 20,
		// The sync's own partial downloads must not wake it again.
		Ignore: func(p string, _ bool) bool { return isTempName(p) },
	}
	w, err := mygo.WatchFiles(ctx, m.Local, options)
	if err != nil {
		options.Poll = true
		options.PollInterval = 30 * time.Second
		w, err = mygo.WatchFiles(ctx, m.Local, options)
	}
	if err != nil {
		stopCurrentWatch(m.ID, ctx)
		emitSyncUpdate(SyncUpdate{m.ID, "watch-error", "Local watcher unavailable; hourly checks remain active: " + err.Error()})
		return
	}
	go func() {
		defer func() { w.Close(); stopCurrentWatch(m.ID, ctx) }()
		for {
			events, err := w.Next(ctx)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					emitSyncUpdate(SyncUpdate{m.ID, "watch-error", "Local watcher stopped; hourly checks remain active: " + err.Error()})
				}
				return
			}
			if len(events) == 0 {
				continue
			}
			// Quick: a local change needs no new list of unchanged server folders.
			if _, err := desktop.enqueueChoice(ctx, m.ID, "", true); err != nil && ctx.Err() == nil {
				emitSyncUpdate(SyncUpdate{m.ID, "error", err.Error()})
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
