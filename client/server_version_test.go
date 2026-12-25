package client

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	versionPath    = "/api/sync/v1/version"
	oldVersionPath = "/ocs/v2.php/apps/gofileserver/version" // goFileServer 1.0.3
)

// versionAccount saves an account for server. Saving checks the server over WebDAV, which is faked here.
func versionAccount(t *testing.T, server, username string) Account {
	t.Helper()
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(207)
		io.WriteString(w, `<multistatus xmlns="DAV:"><response><href>./</href></response></multistatus>`)
	})}
	if err := addAccount(context.Background(), server, username, "secret"); err != nil {
		t.Fatal(err)
	}
	all, err := accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range all {
		if a.Username == username {
			return a
		}
	}
	t.Fatal("account not saved")
	return Account{}
}

func TestServerVersions(t *testing.T) {
	isolateConfig(t)
	if got, err := (Service{}).ServerVersions(); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no accounts: %#v, %v", got, err)
	}

	type reply struct {
		status int
		body   string
	}
	ocs := func(data string) reply {
		return reply{200, `{"ocs":{"meta":{"statuscode":200},"data":` + data + `}}`}
	}
	missing := reply{404, "not found"}
	nextcloud := reply{200, `{"installed":true,"productname":"Nextcloud","versionstring":"30.0.0"}`}
	const reported = "Reports itself as Nextcloud 30.0.0"
	const silent = "the server did not say its version"
	long := strings.Repeat("9", 300)

	var stolen atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { stolen.Add(1) }))
	defer other.Close()
	redirect := reply{302, other.URL}

	cases := []struct {
		name, prefix    string
		api             reply // the new address; missing when not set
		version, status reply // version is the OCS address
		noPassword      bool
		want, wantError string
		asked           string // the requests in order, checked when set
	}{
		{name: "new goFileServer", api: reply{200, `{"product":"goFileServer","version":"1.1.0"}`}, version: missing, status: nextcloud, want: "goFileServer 1.1.0", asked: "api"},
		{name: "new goFileServer, path prefix", prefix: "/files/cloud", api: reply{200, `{"product":"goFileServer","version":"1.1.0"}`}, version: missing, status: nextcloud, want: "goFileServer 1.1.0", asked: "api"},
		{name: "goFileServer 1.0.3", version: ocs(`{"product":"goFileServer","version":"1.0.3"}`), status: nextcloud, want: "goFileServer 1.0.3", asked: "api ocs"},
		{name: "new address without version", api: reply{200, `{}`}, version: ocs(`{"product":"goFileServer","version":"1.0.3"}`), status: nextcloud, want: "goFileServer 1.0.3", asked: "api ocs"},
		{name: "Nextcloud", version: missing, status: nextcloud, want: reported, asked: "api ocs status"},
		{name: "200 without version", version: ocs(`{}`), status: nextcloud, want: reported},
		{name: "refused password", version: reply{401, ""}, status: nextcloud, want: reported},
		{name: "path prefix", prefix: "/files/cloud", version: ocs(`{"product":"goFileServer","version":"1.2.3"}`), status: missing, want: "goFileServer 1.2.3"},
		{name: "path prefix, status.php", prefix: "/cloud", version: missing, status: nextcloud, want: reported, asked: "api ocs status"},
		{name: "no password", version: ocs(`{"product":"goFileServer","version":"1.2.3"}`), status: nextcloud, noPassword: true, want: reported, asked: "status"},
		{name: "redirect", version: redirect, status: redirect, wantError: silent},
		{name: "junk", version: reply{200, "<html>"}, status: reply{200, `{"productname":`}, wantError: silent},
		{name: "wrong types", version: ocs(`[]`), status: reply{200, `{"productname":7,"versionstring":"1"}`}, wantError: silent},
		{name: "oversized", version: ocs(`{"product":"goFileServer","version":"` + long + `"}`), status: nextcloud, want: "goFileServer " + long[:100]},
		{name: "control characters", version: ocs(`{"product":"go\u0000File\u202eServer\n","version":"\t1\u001b.0"}`), status: nextcloud, want: "goFileServer 1.0"},
		{name: "only control characters", version: ocs(`{"product":"goFileServer","version":"\n\u0007 "}`), status: missing, wantError: silent},
		{name: "body over the limit", version: missing, status: reply{200, `{"x":"` + strings.Repeat("a", 1<<20) + `","productname":"Nextcloud","versionstring":"30.0.0"}`}, wantError: silent},
	}
	want := map[string]int{}
	var mu sync.Mutex
	asked := make([][]string, len(cases))
	for i, c := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var answer reply
			var kind string
			switch r.URL.Path {
			case c.prefix + versionPath, c.prefix + oldVersionPath:
				user, password, _ := r.BasicAuth()
				if c.noPassword || user == "" || password != "secret" || r.Header.Get("OCS-APIRequest") != "true" || r.Method != "GET" {
					t.Errorf("%s: version request: %s %v", c.name, r.Method, r.Header)
				}
				kind, answer = "api", cmp.Or(c.api, missing)
				if r.URL.Path == c.prefix+oldVersionPath {
					kind, answer = "ocs", c.version
				}
			case c.prefix + "/status.php":
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.URL.User != nil {
					t.Errorf("%s: status.php got credentials: %v", c.name, r.Header)
				}
				kind, answer = "status", c.status
			default:
				t.Errorf("%s: asked for %s", c.name, r.URL.Path)
				answer = missing
			}
			mu.Lock()
			asked[i] = append(asked[i], kind)
			mu.Unlock()
			if answer.status == 302 {
				http.Redirect(w, r, answer.body+r.URL.Path, http.StatusFound)
				return
			}
			w.WriteHeader(answer.status)
			io.WriteString(w, answer.body)
		}))
		defer server.Close()
		account := versionAccount(t, server.URL+c.prefix, "u"+string(rune('a'+i)))
		if c.noPassword {
			if err := deleteCredential(account.ID); err != nil {
				t.Fatal(err)
			}
		}
		want[account.ID] = i
	}

	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	refused := versionAccount(t, dead.URL, "x-dead")

	// Two servers that never answer: asked one after the other, they would take twice the limit.
	release := make(chan struct{})
	var hungOther atomic.Int32
	hung := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if r.URL.Path != versionPath {
				hungOther.Add(1)
			}
			<-release
		}))
	}
	one, two := hung(), hung()
	defer one.Close()
	defer two.Close()
	defer close(release) // runs first: Close waits for the handlers
	slow := map[string]bool{versionAccount(t, one.URL, "y-slow").ID: true, versionAccount(t, two.URL, "z-slow").ID: true}

	oldTimeout := serverVersionTimeout
	defer func() { serverVersionTimeout = oldTimeout }()
	serverVersionTimeout = 3 * time.Second
	start := time.Now()
	got, err := (Service{}).ServerVersions()
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= 2*serverVersionTimeout {
		t.Errorf("took %v", took)
	}
	all, err := accounts(context.Background())
	if err != nil || len(got) != len(all) {
		t.Fatalf("%d entries for %d accounts, %v", len(got), len(all), err)
	}
	for i, v := range got {
		if v.AccountID != all[i].ID {
			t.Errorf("entry %d is out of order: %+v", i, v)
		}
		switch {
		case v.AccountID == refused.ID:
			if v.Version != "" || !strings.Contains(v.Error, "refused") {
				t.Errorf("dead server: %+v", v)
			}
		case slow[v.AccountID]:
			if v.Version != "" || v.Error != "no answer in time" {
				t.Errorf("slow server: %+v", v)
			}
		default:
			c := cases[want[v.AccountID]]
			if v.Version != c.want || v.Error != c.wantError {
				t.Errorf("%s: %+v, want %q %q", c.name, v, c.want, c.wantError)
			}
		}
	}
	if stolen.Load() != 0 {
		t.Error("a redirect was followed")
	}
	if hungOther.Load() != 0 {
		t.Error("another address was asked after the server did not answer")
	}
	mu.Lock()
	defer mu.Unlock()
	for i, c := range cases {
		if got := strings.Join(asked[i], " "); c.asked != "" && got != c.asked {
			t.Errorf("%s: asked %q, want %q", c.name, got, c.asked)
		}
	}
}
