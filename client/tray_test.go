package client

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

type fakeTrayOps struct {
	folders []Mapping
	fail    string        // SetPaused fails for this folder
	gate    chan struct{} // if set, SetPaused waits until it is closed
	calls   []string
}

func (f *fakeTrayOps) Mappings() ([]Mapping, error) { return slices.Clone(f.folders), nil }
func (f *fakeTrayOps) Queue() QueueState            { return QueueState{Jobs: map[string]SyncUpdate{}} }
func (f *fakeTrayOps) SetPaused(id string, paused bool) error {
	if f.gate != nil {
		<-f.gate
	}
	f.calls = append(f.calls, id)
	if id == f.fail {
		return errors.New("disk full")
	}
	i := slices.IndexFunc(f.folders, func(m Mapping) bool { return m.ID == id })
	f.folders[i].Paused = paused
	return nil
}

func testTray(f *fakeTrayOps) (c *trayController, labels, tips *[]string) {
	labels, tips = new([]string), new([]string)
	c = &trayController{
		ops:       f,
		setStatus: func(s string) { *labels = append(*labels, s) },
		setTip:    func(s string) { *tips = append(*tips, s) },
	}
	return c, labels, tips
}

func TestTrayPauseAllContinuesAfterFailure(t *testing.T) {
	f := &fakeTrayOps{folders: []Mapping{{ID: "a"}, {ID: "b"}, {ID: "c"}}, fail: "b"}
	c, labels, _ := testTray(f)
	if !c.setAll(true) {
		t.Fatal("refused")
	}
	c.bulkDone.Wait()
	if !slices.Equal(f.calls, []string{"a", "b", "c"}) {
		t.Fatalf("calls = %v", f.calls)
	}
	c.refresh(true)
	if got := (*labels)[len(*labels)-1]; !strings.HasSuffix(got, "· 1 failed") {
		t.Fatalf("status = %q", got)
	}
}

func TestTrayRefusesOverlappingBulkActions(t *testing.T) {
	f := &fakeTrayOps{folders: []Mapping{{ID: "a"}}, gate: make(chan struct{})}
	c, labels, _ := testTray(f)
	if !c.setAll(true) {
		t.Fatal("first action refused")
	}
	if c.setAll(false) {
		t.Fatal("second action started while the first ran")
	}
	c.refresh(true)
	if got := (*labels)[len(*labels)-1]; !strings.Contains(got, "busy") {
		t.Fatalf("status = %q", got)
	}
	close(f.gate)
	c.bulkDone.Wait()
	if len(f.calls) != 1 {
		t.Fatalf("calls = %v", f.calls)
	}
	if !c.setAll(false) {
		t.Fatal("refused after the first ended")
	}
	c.bulkDone.Wait()
}

func TestTrayResumeAllIncludesManuallyPaused(t *testing.T) {
	f := &fakeTrayOps{folders: []Mapping{{ID: "running"}, {ID: "manual", Paused: true}}}
	c, _, _ := testTray(f)
	c.setAll(false)
	c.bulkDone.Wait()
	if !slices.Equal(f.calls, []string{"manual"}) || f.folders[1].Paused {
		t.Fatalf("calls = %v, folders = %+v", f.calls, f.folders)
	}
}

func TestTrayRefreshIsThrottled(t *testing.T) {
	select {
	case <-trayChanged: // left over from another test
	default:
	}
	for range 20 {
		emitSyncUpdate(SyncUpdate{State: "progress"})
	}
	if len(trayChanged) != 0 {
		t.Fatal("progress must wait for the ticker")
	}
	for range 20 {
		emitSyncUpdate(SyncUpdate{State: "queue"})
	}
	if len(trayChanged) != 1 {
		t.Fatalf("pending refreshes = %d", len(trayChanged))
	}
	<-trayChanged

	f := &fakeTrayOps{folders: []Mapping{{ID: "a"}}}
	c, labels, tips := testTray(f)
	for range 20 {
		c.refresh(true)
	}
	if len(*labels) != 1 || len(*tips) != 1 {
		t.Fatalf("unchanged state: labels %v, tooltips %v", *labels, *tips)
	}
	f.folders[0].Paused = true
	c.refresh(true)
	if len(*labels) != 2 || (*labels)[1] != "Paused" {
		t.Fatalf("labels = %v", *labels)
	}
}

func TestHideToTray(t *testing.T) {
	for _, c := range []struct{ pref, tray, host, quitting, want bool }{
		{true, true, true, false, true},
		{false, true, true, false, false},
		{true, false, true, false, false},
		{true, true, false, false, false},
		{true, true, true, true, false},
	} {
		if got := hideToTray(c.pref, c.tray, c.host, c.quitting); got != c.want {
			t.Errorf("hideToTray(%v, %v, %v, %v) = %v", c.pref, c.tray, c.host, c.quitting, got)
		}
	}
}
