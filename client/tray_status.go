package client

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// traySummary counts the sync folders by what the tray menu has to tell about them.
type traySummary struct {
	Folders, Active, Waiting, Paused, Offline, Errors, Missing, Skipped, Planned int
}

func summarizeTray(q QueueState, folders []Mapping) traySummary {
	s := traySummary{Folders: len(folders)}
	for _, m := range folders {
		state := q.Jobs[m.ID].State
		switch {
		case m.Error != "":
			s.Errors++
		case m.Paused:
			s.Paused++
		case state == "error":
			s.Errors++
		case state == "missing":
			s.Missing++
		case state == "offline":
			s.Offline++
		case state == "running" || state == "stopping":
			s.Active++
		case state == "stopped" || state == "ignored":
			s.Skipped++
		case state != "done":
			// "waiting", "checking", "idle" or not listed yet: not known to be up to date.
			s.Waiting++
		case q.Planned[m.ID]:
			s.Planned++ // done, but changed since
		}
	}
	return s
}

func (s traySummary) headline() string {
	switch {
	case s.Folders == 0:
		return "No sync folders configured"
	case s.Errors > 0:
		return "Sync errors"
	case s.Missing > 0:
		return "Action needed: local files missing"
	case s.Offline > 0:
		return "Offline, retrying"
	case s.Active+s.Waiting > 0:
		return "Syncing"
	case s.Planned > 0:
		return "Changes waiting"
	case s.Paused == s.Folders:
		return "Paused"
	case s.Skipped > 0:
		return "Not up to date"
	default:
		return "Up to date"
	}
}

// trayStatusLines returns the status text of the tray menu; the first line is the overall state.
func trayStatusLines(q QueueState, folders []Mapping, speed AppStats) []string {
	s := summarizeTray(q, folders)
	lines := []string{s.headline()}
	if s.Active+s.Waiting > 0 {
		lines = append(lines, fmt.Sprintf("%d active · %d waiting", s.Active, s.Waiting))
	}
	for _, c := range []struct {
		label string
		n     int
	}{{"Errors", s.Errors}, {"Missing local files", s.Missing}, {"Retrying", s.Offline}, {"Changes waiting", s.Planned}, {"Paused", s.Paused}, {"Stopped or ignored", s.Skipped}} {
		if c.n > 0 {
			lines = append(lines, fmt.Sprintf("%s: %d", c.label, c.n))
		}
	}
	// What each running folder does now: scanning, or a file with its progress.
	for _, m := range folders {
		job := q.Jobs[m.ID]
		if m.Paused || m.Error != "" || job.State != "running" {
			continue
		}
		parts := strings.Split(job.Message, "\n")
		if len(parts) > 1 {
			parts[0] = path.Base(parts[0]) // the menu has no room for the whole path
		}
		lines = append(lines, filepath.Base(m.Local)+": "+strings.Join(parts, " · "))
	}
	if s.Active > 0 && speed.DownKB+speed.UpKB >= 1 {
		lines = append(lines, fmt.Sprintf("↓ %.0f KB/s · ↑ %.0f KB/s", speed.DownKB, speed.UpKB))
	}
	return lines
}
