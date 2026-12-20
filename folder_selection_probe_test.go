package main

import (
	"context"
	"net/http"
	"testing"
)

func TestProbeRootFileNextcloudShape(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(207)
		w.Write([]byte(`<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">
 <d:response><d:href>/remote.php/dav/files/claude/stress100k/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype><d:getetag>"a"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
 <d:response><d:href>/remote.php/dav/files/claude/stress100k/MBR_1648.NEF</d:href><d:propstat><d:prop><d:resourcetype/><d:getetag>"b"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat><d:propstat><d:prop><d:quota-used-bytes/></d:prop><d:status>HTTP/1.1 404 Not Found</d:status></d:propstat></d:response>
 <d:response><d:href>/remote.php/dav/files/claude/stress100k/photos/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`))
	})}
	if err := addAccount(ctx, "http://files.example.org:18080", "claude", "secret"); err != nil {
		t.Fatal(err)
	}
	as, _ := accounts(ctx)
	defer deleteCredential(as[0].ID)
	if err := addMapping(ctx, as[0].ID, "stress100k", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ms, _ := mappings(ctx)
	nodes, err := (Service{}).RemoteSubfolders(ms[0].ID, "")
	t.Logf("nodes=%+v err=%v", nodes, err)
	if len(nodes) != 2 {
		t.Fatalf("want file and folder, got %+v", nodes)
	}
}
