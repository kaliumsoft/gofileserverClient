package client

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Set at link time, for example -ldflags "-X gofileserverclient/client.commit=abc1234".
var (
	version   = "dev"
	commit    = ""
	buildDate = "unknown"
)

// licenseText is set once by Run, before the window opens.
var licenseText string

// BuildInfo says which build is running, for the footer and the About tab.
type BuildInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
	MyGo    string `json:"mygo"`
	Runtime string `json:"runtime"` // Go version and platform
}

// BuildInfo falls back to the VCS revision Go records, for a plain go build from a checkout.
func (Service) BuildInfo() BuildInfo {
	info := BuildInfo{Version: version, Commit: commit, Date: buildDate, MyGo: "unknown",
		Runtime: fmt.Sprintf("%s %s/%s", runtime.Version(), runtime.GOOS, runtime.GOARCH)}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && info.Commit == "" {
				info.Commit = s.Value
			}
		}
		for _, d := range bi.Deps {
			if d.Path == "github.com/egoist/mygo" {
				info.MyGo = d.Version
			}
		}
	}
	if info.Commit == "" {
		info.Commit = "unknown"
	}
	return info
}

// License returns the license of this program, for the About tab.
func (Service) License() string { return licenseText }
