package client

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const davRoot = "/remote.php/dav/files/test/s"

// fakeDAV is a WebDAV server in memory. Where the sync depends on it, it behaves like GoFileServer:
// each change gives new ETags to the file and to every folder above it, and If-Match works for folders too.
type fakeDAV struct {
	sync.Mutex
	nodes map[string]*davNode // by path in the synced folder "s", which itself is ""
	tags  int
	log   []string // "METHOD path" of each request
	// hook sees each request first. It returns true when it has answered the request itself.
	hook func(w http.ResponseWriter, r *http.Request, p string) bool
}

type davNode struct {
	dir   bool
	data  string
	etag  string
	mtime time.Time
	sum   string // the checksums the server lists, like "SHA1:… MD5:…"
	// noSize leaves the size out of the listing, as some servers do.
	noSize bool
}

// set stores n at p, with the folders above it, or removes p and everything below it when n is nil.
func (f *fakeDAV) set(p string, n *davNode) {
	if n != nil {
		f.nodes[p] = n
	} else {
		for k := range f.nodes {
			if k == p || strings.HasPrefix(k, p+"/") {
				delete(f.nodes, k)
			}
		}
	}
	for ; ; p = path.Dir(p) {
		if p == "." {
			p = ""
		}
		if f.nodes[p] == nil && n != nil {
			f.nodes[p] = &davNode{dir: true}
		}
		if f.nodes[p] != nil {
			f.tags++
			f.nodes[p].etag = fmt.Sprintf(`"%d"`, f.tags)
		}
		if p == "" {
			return
		}
	}
}

func (f *fakeDAV) put(p, data string) {
	f.Lock()
	defer f.Unlock()
	f.set(p, &davNode{data: data})
}

func (f *fakeDAV) rm(p string) {
	f.Lock()
	defer f.Unlock()
	f.set(p, nil)
}

func (f *fakeDAV) read(p string) string {
	f.Lock()
	defer f.Unlock()
	if f.nodes[p] == nil {
		return "<absent>"
	}
	return f.nodes[p].data
}

// tree lists all paths, folders with a "/" at the end.
func (f *fakeDAV) tree() string {
	f.Lock()
	defer f.Unlock()
	var out []string
	for p, n := range f.nodes {
		if p != "" && n.dir {
			p += "/"
		}
		out = append(out, p)
	}
	slices.Sort(out)
	return strings.TrimSpace(strings.Join(out, " "))
}

// requests returns the logged requests that start with one of the prefixes, and all but listings without a prefix.
func (f *fakeDAV) requests(prefixes ...string) []string {
	f.Lock()
	defer f.Unlock()
	return slices.DeleteFunc(slices.Clone(f.log), func(line string) bool {
		if len(prefixes) == 0 {
			return strings.HasPrefix(line, "PROPFIND")
		}
		return !slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(line, prefix) })
	})
}

// onRequest sets the hook and empties the log. The hook runs without the lock, so it can change files.
func (f *fakeDAV) onRequest(hook func(w http.ResponseWriter, r *http.Request, p string) bool) {
	f.Lock()
	defer f.Unlock()
	f.hook, f.log = hook, nil
}

func davEntry(p string, n *davNode) string {
	kind := ""
	if n.dir {
		kind = "<collection/>"
		p = strings.TrimSuffix(p, "/") + "/"
	}
	var href strings.Builder
	xml.EscapeText(&href, []byte((&url.URL{Path: p}).EscapedPath()))
	sums := ""
	if n.sum != "" {
		sums = `<checksums xmlns="http://owncloud.org/ns"><checksum>` + n.sum + `</checksum></checksums>`
	}
	size := "<getcontentlength>" + strconv.Itoa(len(n.data)) + "</getcontentlength>"
	if n.noSize {
		size = ""
	}
	return "<response><href>" + href.String() + "</href><propstat><prop><getetag>" + n.etag + "</getetag><resourcetype>" + kind +
		"</resourcetype>" + size + sums + "</prop><status>HTTP/1.1 200 OK</status></propstat></response>"
}

func (f *fakeDAV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	full := strings.TrimSuffix(r.URL.Path, "/")
	if !strings.HasPrefix(full+"/", davRoot+"/") { // the user's root, asked for when the account is added
		w.WriteHeader(207)
		io.WriteString(w, `<multistatus xmlns="DAV:">`+davEntry(full, &davNode{dir: true})+`</multistatus>`)
		return
	}
	p := strings.Trim(strings.TrimPrefix(full, davRoot), "/")
	f.Lock()
	f.log = append(f.log, strings.TrimSpace(r.Method+" "+p))
	hook := f.hook
	f.Unlock()
	if hook != nil && hook(w, r, p) {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	f.Lock()
	defer f.Unlock()
	n := f.nodes[p]
	parent := f.nodes[strings.TrimPrefix(path.Dir(p), ".")]
	match := r.Header.Get("If-Match")
	switch {
	case (r.Method == "PUT" || r.Method == "MKCOL") && (parent == nil || !parent.dir):
		w.WriteHeader(409)
	case r.Method == "MKCOL" && n != nil:
		w.WriteHeader(405)
	case r.Method == "MKCOL":
		f.set(p, &davNode{dir: true})
		w.WriteHeader(201)
	case r.Method == "PUT" && n != nil && (n.dir || r.Header.Get("If-None-Match") == "*"),
		match != "" && (n == nil || n.etag != match):
		w.WriteHeader(412)
	case r.Method == "PUT":
		n = &davNode{data: string(body)}
		if unix, err := strconv.ParseInt(r.Header.Get("X-OC-MTime"), 10, 64); err == nil {
			n.mtime = time.Unix(unix, 0)
		}
		f.set(p, n)
		w.Header().Set("ETag", n.etag)
		w.WriteHeader(201)
	case n == nil:
		w.WriteHeader(404)
	case r.Method == "DELETE":
		f.set(p, nil)
		w.WriteHeader(204)
	case r.Method == "PROPFIND":
		w.WriteHeader(207)
		io.WriteString(w, `<multistatus xmlns="DAV:">`+davEntry(davRoot+"/"+p, n))
		for k, child := range f.nodes {
			if r.Header.Get("Depth") == "1" && k != "" && strings.TrimPrefix(path.Dir(k), ".") == p {
				io.WriteString(w, davEntry(davRoot+"/"+k, child))
			}
		}
		io.WriteString(w, `</multistatus>`)
	case n.dir:
		w.WriteHeader(405)
	default:
		w.Header().Set("ETag", n.etag)
		http.ServeContent(w, r, "", n.mtime, strings.NewReader(n.data))
	}
}

// dropConnection ends a request without an answer.
func dropConnection(w http.ResponseWriter) {
	c, _, _ := w.(http.Hijacker).Hijack()
	c.Close()
}

// rig is one synced folder: the real client code, a server in memory, and a trash that only records.
type rig struct {
	*testing.T
	dav     *fakeDAV
	m       Mapping
	a       Account
	local   string
	trashed []string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	isolateConfig(t)
	r := &rig{T: t, dav: &fakeDAV{nodes: map[string]*davNode{"": {dir: true, etag: `"0"`}}}, local: t.TempDir()}
	srv := httptest.NewServer(r.dav)
	t.Cleanup(srv.Close)
	old := trashItem
	t.Cleanup(func() { trashItem = old })
	trashItem = func(p string) error {
		r.trashed = append(r.trashed, filepath.Base(p))
		return os.RemoveAll(p)
	}
	ctx := context.Background()
	r.check(addAccount(ctx, srv.URL, "test", "secret"))
	as, err := accounts(ctx)
	r.check(err)
	r.a = as[0]
	t.Cleanup(func() { deleteCredential(r.a.ID) })
	r.check(addMapping(ctx, r.a.ID, "s", r.local))
	ms, err := mappings(ctx)
	r.check(err)
	r.m = ms[0]
	return r
}

func (r *rig) check(err error) {
	r.Helper()
	if err != nil {
		r.Fatal(err)
	}
}

func (r *rig) sync() (string, error) {
	return syncMappingWithOptions(context.Background(), r.m, r.a, syncOptions{})
}

// quickSync runs the sync that the local file watcher starts.
func (r *rig) quickSync() string {
	r.Helper()
	msg, err := syncMappingWithOptions(context.Background(), r.m, r.a, syncOptions{quick: true})
	r.check(err)
	return msg
}

// mustSync runs one sync that has to finish, and returns its result.
func (r *rig) mustSync() string {
	r.Helper()
	msg, err := r.sync()
	r.check(err)
	return msg
}

func (r *rig) path(rel string) string { return filepath.Join(r.local, filepath.FromSlash(rel)) }

func (r *rig) write(rel, data string) {
	r.Helper()
	r.check(os.MkdirAll(filepath.Dir(r.path(rel)), 0755))
	r.check(os.WriteFile(r.path(rel), []byte(data), 0644))
}

func (r *rig) read(rel string) string {
	data, err := os.ReadFile(r.path(rel))
	if err != nil {
		return "<absent>"
	}
	return string(data)
}

// tree lists the local files like fakeDAV.tree.
func (r *rig) tree() string {
	var out []string
	filepath.WalkDir(r.local, func(p string, d os.DirEntry, _ error) error {
		if rel, _ := filepath.Rel(r.local, p); rel != "." && d.IsDir() {
			out = append(out, filepath.ToSlash(rel)+"/")
		} else if rel != "." {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(out)
	return strings.Join(out, " ")
}

// wantTree checks that both sides have exactly these files and folders.
func (r *rig) wantTree(want string) {
	r.Helper()
	if local, server := r.tree(), r.dav.tree(); local != want || server != want {
		r.Fatalf("local  %q\nserver %q\nwant   %q", local, server, want)
	}
}

// wantConflicts checks the list in the Messages tab. Each entry is "path: reason".
func (r *rig) wantConflicts(want ...string) {
	r.Helper()
	rows, err := conflicts(context.Background())
	r.check(err)
	var got []string
	for _, c := range rows {
		got = append(got, c.Path+": "+c.Reason)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		r.Fatalf("conflicts\n got %q\nwant %q", got, want)
	}
}

// waitIdle waits until the desktop queue has nothing left to do.
func (r *rig) waitIdle() {
	r.Helper()
	for range 2000 {
		desktop.Lock()
		idle := len(desktop.running) == 0 && len(desktop.waiting) == 0
		desktop.Unlock()
		if idle {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.Fatal("queue did not drain")
}
