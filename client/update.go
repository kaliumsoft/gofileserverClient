package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// shortcut: only the first page of 100 tags is read, follow the Link header when the repository has more.
var tagsURL = "https://api.github.com/repos/kaliumsoft/gofileserverClient/tags?per_page=100"

var (
	releaseTag = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)
	// A release, optionally with what git describe adds for later commits and local changes.
	builtVersion = regexp.MustCompile(`^(v?\d+\.\d+\.\d+)((?:-\d+-g[0-9a-f]+)?(?:-dirty)?)$`)
)

// UpdateCheck compares the running version with the latest release tag.
type UpdateCheck struct {
	State  string `json:"state"` // current, newer, development or unknown
	Latest string `json:"latest"`
}

func parseRelease(tag string) (v [3]int, ok bool) {
	m := releaseTag.FindStringSubmatch(tag)
	if m == nil {
		return v, false
	}
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func compareVersion(running string, tags []string) (UpdateCheck, error) {
	var res UpdateCheck
	var latest [3]int
	for _, tag := range tags {
		if v, ok := parseRelease(tag); ok && (res.Latest == "" || slices.Compare(v[:], latest[:]) > 0) {
			latest, res.Latest = v, tag
		}
	}
	if res.Latest == "" {
		return res, errors.New("GitHub lists no release versions; try again later")
	}
	res.State = "unknown"
	m := builtVersion.FindStringSubmatch(running)
	if m == nil {
		return res, nil
	}
	base, ok := parseRelease(m[1])
	if !ok {
		return res, nil
	}
	switch {
	case slices.Compare(base[:], latest[:]) < 0:
		res.State = "newer"
	case m[2] != "":
		res.State = "development"
	default:
		res.State = "current"
	}
	return res, nil
}

// CheckForUpdate asks GitHub for the tags of the public repository. It sends nothing about the user or this computer.
func (Service) CheckForUpdate() (UpdateCheck, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tagsURL, nil)
	if err != nil {
		return UpdateCheck{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	// Not davClient: that one refuses redirects and counts sync traffic.
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return UpdateCheck{}, fmt.Errorf("cannot reach GitHub; check the connection and try again: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden, http.StatusTooManyRequests:
		return UpdateCheck{}, fmt.Errorf("GitHub limits how many checks an address can make per hour; try again later (%s)", resp.Status)
	default:
		return UpdateCheck{}, fmt.Errorf("GitHub answered %s; try again later", resp.Status)
	}
	var found []struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&found); err != nil {
		return UpdateCheck{}, fmt.Errorf("GitHub's answer is not readable; try again later: %w", err)
	}
	tags := make([]string, len(found))
	for i, t := range found {
		tags[i] = t.Name
	}
	return compareVersion(version, tags)
}
