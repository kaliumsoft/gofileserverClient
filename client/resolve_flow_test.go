package client

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestResolveConflictThroughQueue(t *testing.T) {
	isolateConfig(t)
	ctx := context.Background()
	old := davClient
	defer func() { davClient = old }()
	oldTrash := trashItem
	defer func() { trashItem = oldTrash }()
	trashItem = os.Remove // the real trash needs the desktop app
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(207)
			w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>./</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response><response><href>file.txt</href><propstat><prop><getetag>"one"</getetag></prop></propstat></response></multistatus>`))
		case "GET":
			w.Write([]byte("server"))
		case "PUT":
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected %s", r.Method)
		}
	})}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(addAccount(ctx, "https://files.example.org", "test", "secret"))
	as, err := accounts(ctx)
	must(err)
	a := as[0]
	defer deleteCredential(a.ID)
	local := t.TempDir()
	must(addMapping(ctx, a.ID, "test", local))
	ms, err := mappings(ctx)
	must(err)
	m := ms[0]
	file := filepath.Join(local, "file.txt")
	must(os.WriteFile(file, []byte("local"), 0600))
	_, err = syncMappingWithOptions(ctx, m, a, syncOptions{})
	must(err)
	cs, err := conflicts(ctx)
	must(err)
	if len(cs) != 1 {
		t.Fatalf("want 1 conflict, got %d", len(cs))
	}
	must((Service{}).ResolveConflicts(m.ID, []string{"file.txt"}, "keep-remote"))
	deadline := time.Now().Add(10 * time.Second)
	for {
		desktop.Lock()
		idle := len(desktop.running) == 0 && len(desktop.waiting) == 0
		desktop.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queue did not drain")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cs, err = conflicts(ctx)
	must(err)
	data, err := os.ReadFile(file)
	must(err)
	desktop.Lock()
	status := desktop.status[m.ID]
	desktop.Unlock()
	if len(cs) != 0 || string(data) != "server" {
		t.Fatalf("conflicts=%v data=%q status=%+v", cs, data, status)
	}
}
