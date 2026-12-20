package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUploadRecordsPutETagWithoutHead(t *testing.T) {
	c := &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" {
			t.Errorf("unexpected %s", r.Method)
		}
		io.Copy(io.Discard, r.Body) // a real server reads the whole upload
		w.Header().Set("ETag", `"v2"`)
		w.WriteHeader(204)
	})}
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	etag, hash, err := upload(context.Background(), c, Account{}, nil, "https://x.test/f", p, "", nil)
	if err != nil || etag != `"v2"` {
		t.Fatal(etag, err)
	}
	if want, _ := fileHash(context.Background(), p); hash != want {
		t.Fatalf("hash %s want %s", hash, want)
	}
}

func TestDownloadKeepsEditMadeDuringTransfer(t *testing.T) {
	p := filepath.Join(t.TempDir(), "doc.txt")
	if err := os.WriteFile(p, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := snapOf(p)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		// The user saves while the body is on the wire.
		os.WriteFile(p, []byte("edited by user"), 0600)
		w.Write([]byte("remote"))
	})}
	_, err = download(context.Background(), c, Account{}, nil, "https://x.test/doc.txt", p, "", &before, nil)
	if err != errLocalChanged {
		t.Fatalf("want errLocalChanged, got %v", err)
	}
	if got, _ := os.ReadFile(p); string(got) != "edited by user" {
		t.Fatalf("edit lost: %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), tempPrefix+"*")); len(left) != 0 {
		t.Fatalf("temp file left: %v", left)
	}
}

func TestListingFailuresAreNotUsable(t *testing.T) {
	if _, ok := (davResponse{Href: "/a", Status: "HTTP/1.1 403 Forbidden"}).prop(); ok {
		t.Fatal("403 entry accepted")
	}
	if _, ok := (davResponse{Href: "/a"}).prop(); ok {
		t.Fatal("entry without properties accepted")
	}
	ok200 := davResponse{Props: []davPropstat{{Status: "HTTP/1.1 404 Not Found"}, {Status: "HTTP/1.1 200 OK"}}}
	if _, ok := ok200.prop(); !ok {
		t.Fatal("200 propstat after a 404 one rejected")
	}
}

func TestDecodeMultistatusRejectsTruncatedBody(t *testing.T) {
	body := `<multistatus xmlns="DAV:"><response><href>/a</href></response><response><href>/b`
	if _, err := decodeMultistatus(strings.NewReader(body)); err == nil {
		t.Fatal("truncated listing accepted")
	}
}

func TestDecodeMultistatusBeyondOldLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<multistatus xmlns="DAV:">`)
	entry := `<response><href>/dir/file-0000000000.txt</href><propstat><prop><getetag>"e"</getetag></prop><status>HTTP/1.1 200 OK</status></propstat></response>`
	n := (17 << 20) / len(entry)
	for i := 0; i < n; i++ {
		b.WriteString(entry)
	}
	b.WriteString(`</multistatus>`)
	rows, err := decodeMultistatus(strings.NewReader(b.String()))
	if err != nil || len(rows) != n {
		t.Fatalf("rows=%d want %d err=%v", len(rows), n, err)
	}
}

func TestUnselectedLocalKeepsAncestorOfSelectedChild(t *testing.T) {
	local := t.TempDir()
	os.MkdirAll(filepath.Join(local, "album", "keep"), 0700)
	os.MkdirAll(filepath.Join(local, "other"), 0700)
	got := unselectedLocal(local, []FolderNode{
		{Rel: "album", Checked: false},
		{Rel: "album/keep", Checked: true},
		{Rel: "other", Checked: false},
	})
	if len(got) != 1 || got[0] != "other" {
		t.Fatalf("got %v, want only other", got)
	}
}

func TestTempNamesAreReserved(t *testing.T) {
	if !isTempName("a/.gfsync-123") || isTempName("a/gfsync") {
		t.Fatal("temp name detection wrong")
	}
}

func TestRemoveMappingStaleIDFailsCleanly(t *testing.T) {
	isolateConfig(t)
	if err := (Service{}).RemoveMapping(strings.Repeat("ab", 16), true); err == nil {
		t.Fatal("want error for a mapping that no longer exists")
	}
}

func TestSelectionKeepsFileAndFolderRulesApart(t *testing.T) {
	rules := selectionRules([]FolderNode{{Rel: "a.txt", Checked: false, File: true}, {Rel: "a.txt", Checked: false}})
	if len(rules) != 2 || rules[0] == rules[1] {
		t.Fatalf("rules %v", rules)
	}
}
