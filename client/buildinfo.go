package client

import "runtime/debug"

// Set at link time, for example -ldflags "-X gofileserverclient/client.commit=abc1234".
var (
	version   = "dev"
	commit    = ""
	buildDate = "unknown"
)

// BuildInfo says which build is running, for the footer and the About tab.
type BuildInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
}

// BuildInfo falls back to the VCS revision Go records, for a plain go build from a checkout.
func (Service) BuildInfo() BuildInfo {
	info := BuildInfo{Version: version, Commit: commit, Date: buildDate}
	if info.Commit == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				if s.Key == "vcs.revision" {
					info.Commit = s.Value
				}
			}
		}
	}
	if info.Commit == "" {
		info.Commit = "unknown"
	}
	return info
}
