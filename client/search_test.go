package client

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSearch(t *testing.T) {
	r := newRig(t) // syncs the server's folder "s"
	r.write("Año & co/plan.txt", "x")
	r.write("top.txt", "x")
	r.check(os.WriteFile(filepath.Join(filepath.Dir(r.local), "outside.txt"), nil, 0o600))
	const api = "/ocs/v2.php/search/providers/files/search"
	entry := func(p, link string) string {
		return `{"title":"` + filepath.Base(p) + `","subline":"in ` + filepath.Dir(p) + `","resourceUrl":"` + link + `","attributes":{"fileId":"7","path":"` + p + `"}}`
	}
	answer := func(paginated bool, cursor string, entries ...string) string {
		return `{"ocs":{"meta":{"statuscode":200},"data":{"name":"Files","isPaginated":` + map[bool]string{true: "true", false: "false"}[paginated] +
			`,"cursor":` + cursor + `,"entries":[` + strings.Join(entries, ",") + `]}}}`
	}
	var status int
	var body string
	var got *http.Request
	old := davClient
	t.Cleanup(func() { davClient = old })
	davClient = &http.Client{CheckRedirect: old.CheckRedirect, Transport: mockDAV(func(w http.ResponseWriter, req *http.Request) {
		got = req
		w.WriteHeader(status)
		w.Write([]byte(body))
	})}
	search := func(code int, text, term string, cursor int) (SearchPage, error) {
		status, body = code, text
		return Service{}.Search(r.a.ID, term, cursor)
	}

	page, err := search(200, answer(true, "50",
		entry("/s/Año & co/plan.txt", "https://files.example.org/?dir=s"),
		entry("/s/top.txt", "/f/7"),
		entry("/s", "javascript:alert(1)"),
		entry("/s/only-remote.txt", ""),
		entry("/s2/top.txt", ""),
		entry("/top.txt", ""),
		entry("/s/../outside.txt", ""),
		`{"title":"no path","subline":"","resourceUrl":""}`,
	), "a+b & ü", 25)
	r.check(err)
	if user, password, _ := got.BasicAuth(); user != "test" || password != "secret" || got.Method != "GET" || got.URL.Path != api || got.Header.Get("OCS-APIRequest") != "true" {
		t.Fatalf("request: %s %s %v", got.Method, got.URL, got.Header)
	}
	if q := got.URL.Query(); q.Get("term") != "a+b & ü" || q.Get("cursor") != "25" || q.Get("limit") != "25" || q.Get("format") != "json" {
		t.Fatalf("query: %s", got.URL.RawQuery)
	}
	server, _ := url.Parse(r.a.Server)
	want := []SearchHit{
		{"plan.txt", "in /s/Año & co", "https://files.example.org/?dir=s", r.path("Año & co/plan.txt")},
		{"top.txt", "in /s", server.JoinPath("f/7").String(), r.path("top.txt")},
		{"s", "in /", "", r.local},
		{"only-remote.txt", "in /s", r.a.Server, ""},
		{"top.txt", "in /s2", r.a.Server, ""},
		{"top.txt", "in /", r.a.Server, ""},
		{"outside.txt", "in /", r.a.Server, ""},
		{"no path", "", r.a.Server, ""},
	}
	if len(page.Hits) != len(want) || page.Next != 50 {
		t.Fatalf("%d hits, next %d: %+v", len(page.Hits), page.Next, page.Hits)
	}
	for i := range want {
		if page.Hits[i] != want[i] {
			t.Errorf("hit %d: got %+v, want %+v", i, page.Hits[i], want[i])
		}
	}

	// The last page: GoFileServer says so, Nextcloud sends an empty one with a cursor.
	for _, last := range []string{answer(false, "null", entry("/s/top.txt", "")), answer(false, "75", entry("/s/top.txt", "")), answer(true, "75")} {
		if page, err = search(200, last, "x", 0); err != nil || page.Next != 0 || page.Hits == nil {
			t.Errorf("last page %s: %+v %v", last, page, err)
		}
	}
	for code, wanted := range map[int]string{404: "does not offer file search", 401: "401", 302: "302", 200: "not readable"} {
		if _, err = search(code, "<html>", "x", 0); err == nil || !strings.Contains(err.Error(), wanted) {
			t.Errorf("status %d: %v", code, err)
		}
	}
	if _, err = (Service{}).Search("missing", "x", 0); err == nil {
		t.Error("searched an unknown account")
	}

	// With the whole account synced, paths start at its top folder. A folder of another account never matches.
	whole := []Mapping{{Remote: "https://h/dav/me2", Local: r.local}, {Remote: "https://h/dav/me", Local: r.local}}
	for p, want := range map[string]string{"/Año & co/plan.txt": r.path("Año & co/plan.txt"), "/": r.local, "": ""} {
		if got := localCopy(whole, "https://h/dav/me", p); got != want {
			t.Errorf("copy of %q in a fully synced account: %q, want %q", p, got, want)
		}
	}
	if got := localCopy(whole[:1], "https://h/dav/me", "/top.txt"); got != "" {
		t.Errorf("found %q in another account's folder", got)
	}
	escaped := []Mapping{{Remote: "https://h/dav/me/A%C3%B1o%20%26%20co", Local: r.path("Año & co")}}
	if got := localCopy(escaped, "https://h/dav/me", "/Año & co/plan.txt"); got != r.path("Año & co/plan.txt") {
		t.Errorf("copy in a folder with special characters: %q", got)
	}
}

func TestShowLocalFileStaysInSyncFolders(t *testing.T) {
	r := newRig(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	r.check(os.WriteFile(outside, nil, 0o600))
	rel, err := filepath.Rel(r.local, outside)
	r.check(err)
	for _, p := range []string{"", outside, r.local + string(filepath.Separator) + rel, r.path("missing.txt")} {
		if (Service{}).ShowLocalFile(p) == nil {
			t.Errorf("showed %q", p)
		}
	}
}
