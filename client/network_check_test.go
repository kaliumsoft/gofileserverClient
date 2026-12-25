package client

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type deadTransport struct{}

func (deadTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("dial tcp: connection refused")
}

func TestCheckServerUnreachable(t *testing.T) {
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: deadTransport{}}
	err := checkServer(context.Background(), Account{Username: "u"}, []byte("p"), "https://files.example.org/dav/")
	if !errors.Is(err, errUnreachable) {
		t.Fatalf("want errUnreachable, got %v", err)
	}
}

func TestCheckServerReachable(t *testing.T) {
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" || r.Header.Get("Depth") != "0" {
			t.Errorf("unexpected probe %s depth %s", r.Method, r.Header.Get("Depth"))
		}
		w.WriteHeader(207)
	})}
	if err := checkServer(context.Background(), Account{Username: "u"}, []byte("p"), "https://files.example.org/dav/"); err != nil {
		t.Fatal(err)
	}
}

// queueRun runs one desktop sync of a folder, and returns its status and whether a retry is planned.
func queueRun(t *testing.T, id string) (SyncUpdate, bool) {
	t.Helper()
	if _, err := desktop.enqueue(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	(&rig{T: t}).waitIdle()
	desktop.backoff.Lock()
	defer desktop.backoff.Unlock()
	return (Service{}).Queue().Jobs[id], desktop.backoff.timers[id] != nil
}

func TestBadCertificateIsNotALostConnection(t *testing.T) {
	isolateConfig(t)
	ctx := context.Background()
	srv := httptest.NewUnstartedServer(&fakeDAV{nodes: map[string]*davNode{"": {dir: true}}})
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	defer srv.Close()
	old := davClient
	defer func() { davClient = old }()
	davClient = srv.Client() // trusts the server, to set up the folder
	if err := addAccount(ctx, srv.URL, "test", "secret"); err != nil {
		t.Fatal(err)
	}
	as, err := accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer deleteCredential(as[0].ID)
	if err := addMapping(ctx, as[0].ID, "s", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ms, err := mappings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	davClient = old
	defer clearBackoff(ms[0].ID)

	status, retry := queueRun(t, ms[0].ID)
	// The text after "x509: " is from the system on a Mac.
	if status.State != "error" || !strings.HasPrefix(status.Message, "the certificate of the server is not accepted: x509: ") || retry {
		t.Fatalf("status %+v, retry %v", status, retry)
	}
	_, err = syncMappingWithOptions(ctx, ms[0], as[0], syncOptions{})
	// isConnectionLoss decides the retries of the CLI, stopsSync whether the run goes on with the next path.
	if err == nil || isConnectionLoss(err) || !stopsSync(err) {
		t.Fatalf("loss %v, stops %v: %v", isConnectionLoss(err), stopsSync(err), err)
	}
}

func TestLostConnectionNamesTheShortCause(t *testing.T) {
	r := newRig(t)
	defer clearBackoff(r.m.ID)
	gone := httptest.NewServer(nil)
	gone.Close()
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: toServer{gone.Listener.Addr().String()}}
	status, retry := queueRun(t, r.m.ID)
	if status.State != "offline" || status.Message != "Connection lost (connection refused); retrying in 2m0s" || !retry {
		t.Fatalf("status %+v, retry %v", status, retry)
	}
}

// toServer sends every request to another address.
type toServer struct{ addr string }

func (s toServer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Host = s.addr
	return http.DefaultTransport.RoundTrip(req)
}

func TestBusyFolderIsRetried(t *testing.T) {
	r := newRig(t)
	defer clearBackoff(r.m.ID)
	unlock, err := lockMappingFile(r.m.ID)
	r.check(err)
	status, retry := queueRun(t, r.m.ID)
	want := "Another GoFileServer Sync process is working on this folder; retrying in 2m0s"
	if status.State != "offline" || status.Message != want || !retry {
		t.Fatalf("status %+v, retry %v", status, retry)
	}
	unlock()
	if status, retry = queueRun(t, r.m.ID); status.State != "done" || retry {
		t.Fatalf("after release: status %+v, retry %v", status, retry)
	}
}

func TestListingsReuseConnections(t *testing.T) {
	var opened atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		time.Sleep(10 * time.Millisecond) // so the requests of one round overlap
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	for range 10 {
		var wg sync.WaitGroup
		for range listWorkers {
			wg.Go(func() {
				res, err := davClient.Get(srv.URL)
				if err != nil {
					t.Error(err)
					return
				}
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
			})
		}
		wg.Wait()
	}
	if n := opened.Load(); n > listWorkers {
		t.Fatalf("%d connections for %d requests at once", n, listWorkers)
	}
}
