package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestCLIRunsOneFolderPerServerAtOnce(t *testing.T) {
	isolateConfig(t)
	ctx := context.Background()
	var mu sync.Mutex
	active, most := map[string]int{}, map[string]int{} // requests at once, per server and in "all"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := func(delta int) {
			mu.Lock()
			defer mu.Unlock()
			for _, key := range []string{r.Host, "all"} {
				active[key] += delta
				most[key] = max(most[key], active[key])
			}
		}
		count(1)
		defer count(-1)
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(207)
		io.WriteString(w, `<multistatus xmlns="DAV:">`+davEntry(r.URL.Path, &davNode{dir: true})+`</multistatus>`)
	})
	one, two := httptest.NewServer(handler), httptest.NewServer(handler)
	defer one.Close()
	defer two.Close()
	// Two accounts on the first server, one on the second.
	for _, account := range [][2]string{{one.URL, "alice"}, {one.URL, "bob"}, {two.URL, "carol"}} {
		if err := addAccount(ctx, account[0], account[1], "secret"); err != nil {
			t.Fatal(err)
		}
	}
	as, err := accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range as {
		defer deleteCredential(a.ID)
		if err := addMapping(ctx, a.ID, "s", t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	clear(most)
	mu.Unlock()
	results, err := syncAllWithOptions(ctx, syncOptions{})
	if err != nil || len(results) != 3 || syncFailures(results) != 0 {
		t.Fatal(results, err)
	}
	if most[one.Listener.Addr().String()] != 1 || most["all"] != 2 {
		t.Fatalf("requests at once: %v", most)
	}
}
