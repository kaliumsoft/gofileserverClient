package main

import (
	"context"
	"database/sql"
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
	missingAction string
	again         bool // a change or a choice came in while this job ran
}

type QueueState struct {
	Parallel bool                  `json:"parallel"`
	CPULevel string                `json:"cpuLevel"`
	Waiting  []string              `json:"waiting"`
	Jobs     map[string]SyncUpdate `json:"jobs"`
}

type syncQueue struct {
	sync.Mutex
	parallel bool
	cpuLevel string
	waiting  []*syncJob
	running  map[string]*syncJob
	status   map[string]SyncUpdate
}

var desktop = syncQueue{parallel: true, running: make(map[string]*syncJob), status: make(map[string]SyncUpdate)}

func loadParallel() (bool, error) {
	ctx := context.Background()
	db, err := openDB(ctx)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var value string
	err = db.QueryRowContext(ctx, "SELECT value FROM registry_state WHERE key='parallel'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return value == "true", err
}

func (Service) SetParallel(enabled bool) error {
	desktop.Lock()
	defer desktop.Unlock()
	ctx := context.Background()
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, "INSERT OR REPLACE INTO registry_state(key,value) VALUES('parallel',?)", fmt.Sprint(enabled)); err != nil {
		return err
	}
	desktop.parallel = enabled
	desktop.dispatch()
	return nil
}

func (Service) Queue() QueueState {
	desktop.Lock()
	defer desktop.Unlock()
	state := QueueState{Parallel: desktop.parallel, CPULevel: desktop.cpuLevel, Waiting: []string{}, Jobs: make(map[string]SyncUpdate)}
	for _, job := range desktop.waiting {
		state.Waiting = append(state.Waiting, job.mapping.ID)
	}
	for id, status := range desktop.status {
		state.Jobs[id] = status
	}
	return state
}

func (q *syncQueue) enqueue(ctx context.Context, id string) ([]SyncResult, error) {
	return q.enqueueChoice(ctx, id, "")
}

func (Service) ResolveMissing(id, action string) error {
	if id == "" || (action != "ignore" && action != "download" && action != "remove") {
		return errors.New("invalid missing folder decision")
	}
	_, err := desktop.enqueueChoice(context.Background(), id, action)
	return err
}

func (q *syncQueue) enqueueChoice(ctx context.Context, id, action string) ([]SyncResult, error) {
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
		if job := q.running[m.ID]; job != nil {
			job.again = true
		} else if !slices.ContainsFunc(q.waiting, func(j *syncJob) bool { return j.mapping.ID == m.ID }) {
			q.waiting = append(q.waiting, &syncJob{mapping: m, account: a, server: strings.ToLower(u.Host), missingAction: action})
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
		ctx, cancel := context.WithCancel(context.Background())
		job.cancel = cancel
		id := job.mapping.ID
		q.running[id] = job
		q.status[id] = SyncUpdate{id, "running", "Preparing sync…"}
		go q.run(ctx, job)
	}
	emitSyncUpdate(SyncUpdate{State: "queue"})
}

func (q *syncQueue) run(ctx context.Context, job *syncJob) {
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
	msg, err := syncMappingWithOptions(ctx, job.mapping, job.account, syncOptions{activity: activity, missingAction: job.missingAction})
	q.Lock()
	state := "done"
	if ctx.Err() != nil {
		state, msg = "stopped", "Stopped"
		// Discard pending watcher events from partial downloads and their cleanup.
		stopWatch(id)
	} else if isConnectionLoss(err) {
		// Retry from the saved baseline: finished files are not transferred again.
		delay := scheduleRetry(id)
		state, msg = "offline", fmt.Sprintf("Connection lost; retrying in %s", delay)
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
	q.status[id] = SyncUpdate{id, state, msg}
	// Offline folders have their own retry, and missing ones wait for an answer.
	if job.again && state != "offline" && state != "missing" {
		q.waiting = append(q.waiting, &syncJob{mapping: job.mapping, account: job.account, server: job.server})
		q.status[id] = SyncUpdate{id, "waiting", "Waiting"}
	}
	q.dispatch()
	q.Unlock()
	if state == "stopped" {
		watchMappingByID(id)
	}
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
