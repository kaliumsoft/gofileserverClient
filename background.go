package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

type mappingWatch struct {
	ctx    context.Context
	cancel context.CancelFunc
}

var background = struct {
	sync.Mutex
	ctx      context.Context
	watching map[string]mappingWatch
}{watching: map[string]mappingWatch{}}

func startBackgroundSync() {
	background.Lock()
	if background.ctx != nil {
		background.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	background.ctx = ctx
	background.Unlock()
	// Quit cancels runs but keeps folders as they are, so they resume on next start.
	mygo.App.OnQuit(func() { cancel(); stopRunning("") })
	mygo.Network.OnChanged(func(status mygo.NetworkStatus) {
		if !status.Online {
			go func() {
				markPendingAll(ctx)
				emitSyncUpdate(SyncUpdate{State: "offline", Message: "Offline; changes will reconcile after reconnect"})
			}()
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

func watchAllMappings() {
	background.Lock()
	ctx := background.ctx
	background.Unlock()
	if ctx == nil || ctx.Err() != nil {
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
	background.Lock()
	ctx := background.ctx
	background.Unlock()
	if ctx == nil || ctx.Err() != nil {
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
	if m.Paused {
		return
	}
	background.Lock()
	if background.watching[m.ID].cancel != nil {
		background.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	background.watching[m.ID] = mappingWatch{ctx, cancel}
	background.Unlock()
	if err := os.MkdirAll(m.Local, 0700); err != nil {
		stopCurrentWatch(m.ID, ctx)
		emitSyncUpdate(SyncUpdate{m.ID, "error", "Local folder watch failed: " + err.Error()})
		return
	}
	options := mygo.FileWatchOptions{Recursive: true, Debounce: 750 * time.Millisecond}
	w, err := mygo.WatchFiles(ctx, m.Local, options)
	if err != nil {
		options.Poll = true
		options.PollInterval = 30 * time.Second
		options.MaxEntries = 131072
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
			if _, err := desktop.enqueue(ctx, m.ID); err != nil && ctx.Err() == nil {
				emitSyncUpdate(SyncUpdate{m.ID, "error", err.Error()})
			}
		}
	}()
}

func stopWatch(id string) { stopCurrentWatch(id, nil) }

func stopCurrentWatch(id string, ctx context.Context) {
	background.Lock()
	defer background.Unlock()
	watch := background.watching[id]
	if watch.cancel != nil && (ctx == nil || watch.ctx == ctx) {
		watch.cancel()
		delete(background.watching, id)
	}
}

func syncMappingByID(id string) {
	background.Lock()
	ctx := background.ctx
	background.Unlock()
	if ctx == nil || ctx.Err() != nil {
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
	// Show each folder as checking until its sync starts (queued folders replace this).
	if ms, err := mappings(ctx); err == nil {
		desktop.Lock()
		for _, m := range ms {
			if !m.Paused {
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

func markPendingAll(ctx context.Context) {
	ms, err := mappings(ctx)
	if err != nil {
		return
	}
	for _, m := range ms {
		if !m.Paused {
			db, err := openMappingDB(ctx, m.ID)
			if err != nil {
				continue
			}
			_ = recordPending(ctx, db, m.ID)
			db.Close()
		}
	}
}

// serverHost returns the host part of a remote WebDAV URL, for status messages.
func serverHost(remote string) string {
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		return u.Host
	}
	return remote
}
