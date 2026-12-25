package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompareVersionForUpdate(t *testing.T) {
	tags := []string{"v0.2.2", "v0.2.3", "v0.2.0"}
	for _, c := range []struct {
		name, running string
		tags          []string
		state, latest string
	}{
		{"equal", "v0.2.3", tags, "current", "v0.2.3"},
		{"older", "v0.2.2", tags, "newer", "v0.2.3"},
		{"newer than every tag", "v0.3.0", tags, "current", "v0.2.3"},
		{"numeric, not text or list order", "v0.9.0", []string{"v0.9.0", "v0.10.0", "v0.2.0"}, "newer", "v0.10.0"},
		{"development ahead", "v0.2.3-14-g13c4367", tags, "development", "v0.2.3"},
		{"development behind", "v0.2.2-14-g13c4367", tags, "newer", "v0.2.3"},
		{"dirty", "v0.2.3-dirty", tags, "development", "v0.2.3"},
		{"development and dirty", "v0.2.3-14-g13c4367-dirty", tags, "development", "v0.2.3"},
		{"dirty and behind", "v0.2.2-dirty", tags, "newer", "v0.2.3"},
		{"dev", "dev", tags, "unknown", "v0.2.3"},
		{"hash", "13c4367", tags, "unknown", "v0.2.3"},
		{"running pre-release", "v0.2.3-rc1", tags, "unknown", "v0.2.3"},
		{"no v", "0.2.3", []string{"0.2.3"}, "current", "0.2.3"},
		{"junk and pre-releases", "v0.2.3", []string{"v9.0.0-rc1", "v9", "v9.0", "v9.0.0.1", "release-9.0.0", "nightly", "v99999999999999999999.0.0", "v0.2.3"}, "current", "v0.2.3"},
	} {
		got, err := compareVersion(c.running, c.tags)
		if err != nil || got.State != c.state || got.Latest != c.latest {
			t.Errorf("%s: compareVersion(%q) = %+v, %v; want %s %s", c.name, c.running, got, err, c.state, c.latest)
		}
	}
	if _, err := compareVersion("v0.2.3", []string{"nightly"}); err == nil {
		t.Error("no release tags: want an error")
	}
}

func TestCheckForUpdate(t *testing.T) {
	oldURL, oldVersion := tagsURL, version
	defer func() { tagsURL, version = oldURL, oldVersion }()
	version = "v0.2.2-7-gfeedbee"

	status, body := http.StatusOK, `[{"name":"v0.2.3"},{"name":"v0.2.2"}]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ := io.ReadAll(r.Body)
		all := r.URL.String() + string(sent)
		for name, values := range r.Header {
			all += name + strings.Join(values, " ")
		}
		if strings.Contains(all, "0.2.2") || strings.Contains(all, "feedbee") {
			t.Errorf("the request carries the running version: %s", all)
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.URL.User != nil {
			t.Errorf("the request carries credentials: %s", all)
		}
		if agent := r.Header.Get("User-Agent"); !strings.HasPrefix(agent, "Go-http-client/") {
			t.Errorf("User-Agent = %q", agent)
		}
		if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
			t.Errorf("Accept = %q", got)
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	defer server.Close()
	tagsURL = server.URL

	got, err := (Service{}).CheckForUpdate()
	if err != nil || got != (UpdateCheck{State: "newer", Latest: "v0.2.3"}) {
		t.Fatalf("CheckForUpdate() = %+v, %v", got, err)
	}
	for _, c := range []struct {
		status     int
		body, want string
	}{
		{http.StatusForbidden, "{}", "per hour; try again later"},
		{http.StatusTooManyRequests, "{}", "per hour; try again later"},
		{http.StatusInternalServerError, "", "answered 500"},
		{http.StatusOK, `[{"name":`, "not readable"},
		{http.StatusOK, `[]`, "no release versions"},
	} {
		status, body = c.status, c.body
		if _, err := (Service{}).CheckForUpdate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("status %d, body %q: error = %v, want %q", c.status, c.body, err, c.want)
		}
	}
	server.Close()
	if _, err := (Service{}).CheckForUpdate(); err == nil || !strings.Contains(err.Error(), "cannot reach GitHub") {
		t.Errorf("closed server: error = %v", err)
	}
}
