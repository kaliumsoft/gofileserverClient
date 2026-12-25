package client

import (
	"slices"
	"testing"
)

func TestTrayStatusLines(t *testing.T) {
	folder := func(id string) Mapping { return Mapping{ID: id, Local: "/home/a/" + id} }
	paused := func(id string) Mapping { m := folder(id); m.Paused = true; return m }
	jobs := func(pairs ...string) QueueState {
		q := QueueState{Jobs: map[string]SyncUpdate{}}
		for i := 0; i < len(pairs); i += 3 {
			q.Jobs[pairs[i]] = SyncUpdate{pairs[i], pairs[i+1], pairs[i+2]}
		}
		return q
	}
	planned := func(q QueueState) QueueState { q.Planned = map[string]bool{"a": true}; return q }
	broken := folder("b")
	broken.Error = "history unreadable"
	for _, test := range []struct {
		name    string
		queue   QueueState
		folders []Mapping
		speed   AppStats
		want    []string
	}{
		{"no folders", QueueState{}, nil, AppStats{DownKB: 9}, []string{"No sync folders configured"}},
		{"up to date", jobs("a", "done", "", "b", "done", ""), []Mapping{folder("a"), folder("b")}, AppStats{DownKB: 9},
			[]string{"Up to date"}},
		{"changes waiting", planned(jobs("a", "done", "", "b", "done", "")), []Mapping{folder("a"), folder("b")}, AppStats{},
			[]string{"Changes waiting", "Changes waiting: 1"}},
		{"paused, offline and errors",
			jobs("a", "paused", "", "c", "offline", "", "d", "error", "no"),
			[]Mapping{paused("a"), broken, folder("c"), folder("d")}, AppStats{},
			[]string{"Sync errors", "Errors: 2", "Retrying: 1", "Paused: 1"}},
		{"offline", jobs("a", "offline", ""), []Mapping{folder("a")}, AppStats{}, []string{"Offline, retrying", "Retrying: 1"}},
		{"missing", jobs("a", "missing", ""), []Mapping{folder("a")}, AppStats{},
			[]string{"Action needed: local files missing", "Missing local files: 1"}},
		{"active and waiting",
			jobs("a", "running", "docs/sub/f.txt\nUploading 1 MB of 2 MB at 1 MB/s\n1 of 3 files",
				"b", "running", "Scanning local folder · 5 entries · 0 uploaded, 0 downloaded",
				"c", "waiting", "Waiting", "d", "checking", "Queued."),
			[]Mapping{folder("a"), folder("b"), folder("c"), folder("d")}, AppStats{DownKB: 2.4, UpKB: 1024},
			[]string{
				"Syncing", "2 active · 2 waiting",
				"a: f.txt · Uploading 1 MB of 2 MB at 1 MB/s · 1 of 3 files",
				"b: Scanning local folder · 5 entries · 0 uploaded, 0 downloaded",
				"↓ 2 KB/s · ↑ 1024 KB/s",
			}},
		{"not listed yet", QueueState{}, []Mapping{folder("a")}, AppStats{}, []string{"Syncing", "0 active · 1 waiting"}},
		{"manually paused", jobs("a", "done", ""), []Mapping{paused("a")}, AppStats{}, []string{"Paused", "Paused: 1"}},
		{"ignored", jobs("a", "ignored", ""), []Mapping{folder("a")}, AppStats{},
			[]string{"Not up to date", "Stopped or ignored: 1"}},
	} {
		if got := trayStatusLines(test.queue, test.folders, test.speed); !slices.Equal(got, test.want) {
			t.Errorf("%s: got %q, want %q", test.name, got, test.want)
		}
	}
}
