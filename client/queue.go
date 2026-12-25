package client

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type syncJob struct {
	mapping       Mapping
	account       Account
	server        string
	cancel        context.CancelFunc
	done          chan struct{} // closed when the run has returned
	missingAction string
	again         bool // a change or a choice came in while this job ran
	quick         bool // only the local file watcher asked for this run
	againQuick    bool // and only it asked for the run after this one
}

// finishedRun is what the file watcher needs to know about the last run of a folder.
type finishedRun struct {
	ended   time.Time
	changed bool // it transferred or deleted something
}

type QueueState struct {
	Parallel bool                  `json:"parallel"`
	CPULevel string                `json:"cpuLevel"`
	Waiting  []string              `json:"waiting"`
	Jobs     map[string]SyncUpdate `json:"jobs"`
	Watchers map[string]string     `json:"watchers"` // status line of the watchers that still read their folder or wait to check it
	Planned  map[string]bool       `json:"planned"`  // folders with changes that a delayed sync will look at
}

type syncQueue struct {
	sync.Mutex
	base     context.Context // cancelled at app quit; nil while background sync never started
	parallel bool
	cpuLevel string
	waiting  []*syncJob
	running  map[string]*syncJob
	finished map[string]finishedRun // the last run of each folder
	status   map[string]SyncUpdate
	// These two have their own locks: run holds the queue lock while it plans a retry or stops a watch.
	background struct {
		sync.Mutex
		ctx      context.Context // of the watchers and automatic syncs; nil while background sync never started
		watching map[string]mappingWatch
	}
	backoff struct {
		sync.Mutex
		failures map[string]int
		timers   map[string]*time.Timer // the pending retry of each folder
	}
}

var desktop = syncQueue{parallel: true, running: make(map[string]*syncJob), status: make(map[string]SyncUpdate)}

func loadParallel() (bool, error) {
	value, ok, err := getSetting(context.Background(), "parallel")
	return !ok || value == "true", err
}

func (Service) SetParallel(enabled bool) error {
	desktop.Lock()
	defer desktop.Unlock()
	if err := setSetting(context.Background(), "parallel", fmt.Sprint(enabled)); err != nil {
		return err
	}
	desktop.parallel = enabled
	desktop.dispatch()
	return nil
}

// TrayHideEnabled says whether closing or minimizing hides the window in the system tray; on by default.
func (Service) TrayHideEnabled() (bool, error) {
	value, ok, err := getSetting(context.Background(), "tray_hide")
	return !ok || value == "true", err
}

func (Service) SetTrayHide(enabled bool) error {
	return setSetting(context.Background(), "tray_hide", fmt.Sprint(enabled))
}

func (Service) Queue() QueueState {
	desktop.Lock()
	defer desktop.Unlock()
	state := QueueState{Parallel: desktop.parallel, CPULevel: desktop.cpuLevel, Waiting: []string{}, Jobs: make(map[string]SyncUpdate), Watchers: map[string]string{}, Planned: map[string]bool{}}
	for _, job := range desktop.waiting {
		state.Waiting = append(state.Waiting, job.mapping.ID)
	}
	for id, status := range desktop.status {
		state.Jobs[id] = status
	}
	desktop.background.Lock()
	defer desktop.background.Unlock()
	for id, watch := range desktop.background.watching {
		if text := watch.progress(); text != "" {
			state.Watchers[id] = text
		}
		if watch.planned.Load() != 0 {
			state.Planned[id] = true
		}
	}
	return state
}

// enqueue asks for a complete run.
func (q *syncQueue) enqueue(ctx context.Context, id string) ([]SyncResult, error) {
	return q.enqueueChoice(ctx, id, "", false)
}

func (Service) ResolveMissing(id, action string) error {
	if id == "" || (action != "ignore" && action != "download" && action != "remove") {
		return errors.New("invalid missing folder decision")
	}
	_, err := desktop.enqueueChoice(context.Background(), id, action, false)
	return err
}

// enqueueChoice adds a run for one folder, or for all with "". A quick run is one for a local change only.
func (q *syncQueue) enqueueChoice(ctx context.Context, id, action string, quick bool) ([]SyncResult, error) {
	ms, err := readMappings(ctx, id)
	if err != nil {
		return nil, err
	}
	if id != "" && len(ms) == 0 {
		return nil, fmt.Errorf("unknown mapping %q", id)
	}
	as, err := accounts(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]Account{}
	for _, a := range as {
		byID[a.ID] = a
	}
	q.Lock()
	defer q.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	results := make([]SyncResult, 0, len(ms))
	for _, m := range ms {
		if _, gone := removing.Load(m.ID); gone {
			continue
		}
		if m.Error != "" {
			q.status[m.ID] = SyncUpdate{m.ID, "error", m.Error}
			results = append(results, SyncResult{m.ID, m.Error})
			continue
		}
		state := q.status[m.ID].State
		if action != "" && (state != "missing" || m.Paused) {
			return nil, errors.New("this folder is no longer awaiting a decision")
		}
		if action == "ignore" {
			q.status[m.ID] = SyncUpdate{m.ID, "ignored", "Ignored until restart"}
			continue
		}
		if state == "ignored" || (state == "missing" && action == "") {
			continue
		}
		if m.Paused {
			results = append(results, SyncResult{m.ID, "Paused"})
			continue
		}
		a, ok := byID[m.AccountID]
		if !ok {
			return nil, fmt.Errorf("mapping %s has no account", m.ID)
		}
		u, err := url.Parse(a.Server)
		if err != nil {
			return nil, err
		}
		// A request for a complete run always wins over one for a quick run.
		if job := q.running[m.ID]; job != nil {
			job.againQuick = quick && (!job.again || job.againQuick)
			job.again = true
		} else if i := slices.IndexFunc(q.waiting, func(j *syncJob) bool { return j.mapping.ID == m.ID }); i >= 0 {
			q.waiting[i].quick = q.waiting[i].quick && quick
		} else {
			q.waiting = append(q.waiting, &syncJob{mapping: m, account: a, server: strings.ToLower(u.Host), missingAction: action, quick: quick})
			q.status[m.ID] = SyncUpdate{m.ID, "waiting", "Waiting"}
		}
		results = append(results, SyncResult{m.ID, q.status[m.ID].Message})
	}
	q.dispatch()
	return results, nil
}

// The first waiting job whose server is free can run.
func (q *syncQueue) next() int {
	if !q.parallel && len(q.running) > 0 {
		return -1
	}
outer:
	for i, job := range q.waiting {
		for _, active := range q.running {
			if active.server == job.server {
				continue outer
			}
		}
		return i
	}
	return -1
}

func (q *syncQueue) dispatch() {
	for {
		i := q.next()
		if i < 0 {
			break
		}
		job := q.waiting[i]
		q.waiting = slices.Delete(q.waiting, i, i+1)
		base := q.base
		if base == nil {
			base = context.Background()
		}
		ctx, cancel := context.WithCancel(base)
		job.cancel = cancel
		job.done = make(chan struct{})
		id := job.mapping.ID
		q.running[id] = job
		q.status[id] = SyncUpdate{id, "running", "Preparing sync…"}
		q.dropPlan(id)
		go q.run(ctx, job)
	}
	emitSyncUpdate(SyncUpdate{State: "queue"})
}

func (q *syncQueue) run(ctx context.Context, job *syncJob) {
	defer close(job.done)
	id := job.mapping.ID
	var last time.Time
	activity := func(detail string) {
		if time.Since(last) < 250*time.Millisecond {
			return
		}
		last = time.Now()
		q.Lock()
		defer q.Unlock()
		if ctx.Err() != nil {
			return
		}
		q.status[id] = SyncUpdate{id, "running", detail}
		emitSyncUpdate(SyncUpdate{id, "progress", detail})
	}
	changed := false
	msg, err := syncMappingWithOptions(ctx, job.mapping, job.account, syncOptions{activity: activity, missingAction: job.missingAction, quick: job.quick, changed: &changed})
	q.Lock()
	state := "done"
	if ctx.Err() != nil {
		state, msg = "stopped", "Stopped"
		// Discard pending watcher events from partial downloads and their cleanup.
		stopWatch(id)
	} else if isConnectionLoss(err) {
		// Retry from the saved baseline: finished files are not transferred again.
		delay := scheduleRetry(id)
		state, msg = "offline", fmt.Sprintf("Connection lost (%s); retrying in %s", shortCause(err), delay)
	} else if errors.Is(err, errMappingBusy) {
		// A file saved now must not wait for the next change or the hourly check.
		state, msg = "offline", fmt.Sprintf("Another GoFileServer Sync process is working on this folder; retrying in %s", scheduleRetry(id))
	} else if cause := certError(err); cause != nil {
		state, msg = "error", "the certificate of the server is not accepted: "+cause.Error()
	} else if errors.Is(err, errMissingLocal) {
		state, msg = "missing", "Local files missing. Choose how to proceed."
	} else if err != nil {
		state, msg = "error", err.Error()
	}
	if state == "done" {
		clearBackoff(id)
	}
	job.cancel()
	delete(q.running, id)
	if q.finished == nil {
		q.finished = map[string]finishedRun{}
	}
	q.finished[id] = finishedRun{time.Now(), changed}
	q.status[id] = SyncUpdate{id, state, msg}
	// Offline folders have their own retry, and missing ones wait for an answer.
	if job.again && state != "offline" && state != "missing" {
		q.waiting = append(q.waiting, &syncJob{mapping: job.mapping, account: job.account, server: job.server, quick: job.againQuick})
		q.status[id] = SyncUpdate{id, "waiting", "Waiting"}
	}
	q.dispatch()
	q.Unlock()
	// "done" too: a folder with unreadable history has no watcher until it works again.
	if state == "stopped" || state == "done" {
		watchMappingByID(id)
	}
}

// lastRun reports whether a run of folder id is going on, and what the last finished one did.
func (q *syncQueue) lastRun(id string) (running bool, last finishedRun) {
	q.Lock()
	defer q.Unlock()
	return q.running[id] != nil, q.finished[id]
}

// StopSync is the user's Stop: it cancels the run or queued job of one folder ("" for all)
// and keeps those folders paused, so they stay stopped after a restart.
func (Service) StopSync(id string) {
	for _, mid := range activeMappingIDs(id) {
		if err := setPaused(context.Background(), mid, true); err != nil {
			emitSyncUpdate(SyncUpdate{mid, "error", err.Error()})
		}
	}
	stopRunning(id)
}

// activeMappingIDs lists folders with a queued job or a run; "" means all.
func activeMappingIDs(id string) []string {
	desktop.Lock()
	defer desktop.Unlock()
	var ids []string
	for _, j := range desktop.waiting {
		if id == "" || j.mapping.ID == id {
			ids = append(ids, j.mapping.ID)
		}
	}
	for mid := range desktop.running {
		if id == "" || mid == id {
			ids = append(ids, mid)
		}
	}
	return ids
}

// stopRunning cancels without changing the saved pause state; used at quit and by Pause.
func stopRunning(id string) {
	desktop.Lock()
	defer desktop.Unlock()
	desktop.waiting = slices.DeleteFunc(desktop.waiting, func(j *syncJob) bool {
		mid := j.mapping.ID
		if id != "" && mid != id {
			return false
		}
		desktop.status[mid] = SyncUpdate{mid, "stopped", "Stopped"}
		return true
	})
	for mid, job := range desktop.running {
		if id == "" || mid == id {
			desktop.status[mid] = SyncUpdate{mid, "stopping", "Stopping…"}
			job.again = false // only a request made after this stop counts
			job.cancel()
		}
	}
	desktop.dispatch()
}

// quitWait is how long quit waits for cancelled runs to remove their temporary files.
const quitWait = 5 * time.Second

// wait blocks until no run is left or limit has passed, and returns the number of runs left.
func (q *syncQueue) wait(limit time.Duration) int {
	timeout := time.After(limit)
	for {
		q.Lock()
		left := len(q.running)
		var done chan struct{}
		for _, job := range q.running {
			done = job.done
			break
		}
		q.Unlock()
		if left == 0 {
			return 0
		}
		select {
		case <-done:
		case <-timeout:
			return left
		}
	}
}

func (Service) MoveSync(id string, delta int) error {
	desktop.Lock()
	defer desktop.Unlock()
	return desktop.move(id, delta)
}

func (q *syncQueue) move(id string, delta int) error {
	i := slices.IndexFunc(q.waiting, func(j *syncJob) bool { return j.mapping.ID == id })
	target := i + delta
	if (delta != 1 && delta != -1) || i < 0 || target < 0 || target >= len(q.waiting) {
		return errors.New("cannot move this job")
	}
	q.waiting[i], q.waiting[target] = q.waiting[target], q.waiting[i]
	emitSyncUpdate(SyncUpdate{State: "queue"})
	return nil
}
