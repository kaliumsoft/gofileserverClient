package client

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeLogin is a server with Login Flow v2 that approves after some polls.
type fakeLogin struct {
	start, poll     int // status of a refused start or poll
	login, endpoint string
	user            string
	pending         int
	polls           atomic.Int32
	agent           string
	opened          []string
	onOpen          func()
	onVerify        func()
	openErr         error
}

const loginServer = "https://files.example.org"

func newFakeLogin(t *testing.T) *fakeLogin {
	t.Helper()
	isolateConfig(t)
	f := &fakeLogin{login: loginServer + "/index.php/login/v2/flow/abc", endpoint: loginServer + ":443/index.php/login/v2/poll", user: "Alice"}
	oldClient, oldOpen, oldInterval, oldTTL := davClient, openBrowser, loginPollInterval, loginFlowTTL
	t.Cleanup(func() {
		davClient, openBrowser, loginPollInterval, loginFlowTTL = oldClient, oldOpen, oldInterval, oldTTL
	})
	loginPollInterval, loginFlowTTL = time.Millisecond, time.Minute
	openBrowser = func(url string) error {
		f.opened = append(f.opened, url)
		if f.onOpen != nil {
			f.onOpen()
		}
		return f.openErr
	}
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PROPFIND":
			if f.onVerify != nil {
				f.onVerify()
			}
			if _, password, _ := r.BasicAuth(); password != "new-token" && password != "old-token" {
				w.WriteHeader(401)
				return
			}
			w.WriteHeader(207)
			w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>/remote.php/dav/files/alice/</href></response></multistatus>`))
		case r.Method == "POST" && r.URL.Path == "/index.php/login/v2":
			if f.start != 0 {
				w.WriteHeader(f.start)
				return
			}
			f.agent = r.UserAgent()
			w.Write([]byte(`{"poll":{"token":"secret-poll","endpoint":"` + f.endpoint + `"},"login":"` + f.login + `"}`))
		case r.Method == "POST" && r.URL.Path == "/index.php/login/v2/poll":
			n := int(f.polls.Add(1))
			switch {
			case r.PostFormValue("token") != "secret-poll":
				w.WriteHeader(400)
			case f.poll != 0:
				w.WriteHeader(f.poll)
			case n == 1:
				w.WriteHeader(503)
			case n <= f.pending:
				w.WriteHeader(404)
			default:
				w.Write([]byte(`{"server":"https://elsewhere.example.org","loginName":"` + f.user + `","appPassword":"new-token"}`))
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	})}
	return f
}

func savedAccounts(t *testing.T) []Account {
	t.Helper()
	as, err := accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return as
}

func TestBrowserSignIn(t *testing.T) {
	f := newFakeLogin(t)
	f.pending = 3
	if err := (Service{}).SignIn("", loginServer+"/", " Home "); err != nil {
		t.Fatal(err)
	}
	as := savedAccounts(t)
	if len(as) != 1 || as[0].Server != loginServer || as[0].Username != "alice" || as[0].Alias != "Home" || f.polls.Load() != 4 {
		t.Fatal(as, f.polls.Load())
	}
	defer deleteCredential(as[0].ID)
	if password, err := loadCredential(as[0].ID); err != nil || string(password) != "new-token" {
		t.Fatalf("stored %q: %v", password, err)
	}
	if len(f.opened) != 1 || f.opened[0] != f.login || !strings.HasPrefix(f.agent, "GoFileServer Sync (") {
		t.Fatal(f.opened, f.agent)
	}
}

func TestBrowserSignInRenewsPassword(t *testing.T) {
	f := newFakeLogin(t)
	if err := addAccount(context.Background(), loginServer, "alice", "old-token"); err != nil {
		t.Fatal(err)
	}
	id := savedAccounts(t)[0].ID
	defer deleteCredential(id)
	stored := func(want string) {
		t.Helper()
		as := savedAccounts(t)
		password, err := loadCredential(id)
		if len(as) != 1 || as[0].ID != id || as[0].Username != "alice" || err != nil || string(password) != want {
			t.Fatalf("%v, stored %q: %v", as, password, err)
		}
	}
	f.user = "bob"
	err := (Service{}).SignIn(id, loginServer, "")
	if err == nil || !strings.Contains(err.Error(), `signed in as "bob"`) {
		t.Fatal(err)
	}
	stored("old-token")
	opened := len(f.opened)
	if err := (Service{}).SignIn(id, "https://other.example.org", ""); err == nil || len(f.opened) != opened {
		t.Fatal(err)
	}
	f.user = "ALICE"
	f.polls.Store(0)
	if err := (Service{}).SignIn(id, loginServer, ""); err != nil {
		t.Fatal(err)
	}
	stored("new-token")
}

func TestBrowserSignInWaitsForSync(t *testing.T) {
	f := newFakeLogin(t)
	if err := addAccount(context.Background(), loginServer, "alice", "old-token"); err != nil {
		t.Fatal(err)
	}
	id := savedAccounts(t)[0].ID
	defer deleteCredential(id)
	stored := func(want string) {
		t.Helper()
		if password, err := loadCredential(id); err != nil || string(password) != want {
			t.Fatalf("stored %q: %v", password, err)
		}
	}
	sync := serverLock(loginServer) // a sync holds the read side

	sync.RLock()
	err := (Service{}).SignIn(id, loginServer, "")
	sync.RUnlock()
	if !errors.Is(err, errSyncRunning) || len(f.opened) != 0 || f.agent != "" {
		t.Fatal(err, f.opened)
	}

	// A sync starts while the user approves, and Cancel stops the wait for it.
	f.onOpen = sync.RLock
	verified := 0
	f.onVerify = func() {
		if verified++; verified == 2 {
			(Service{}).SignInCancel()
		}
	}
	err = (Service{}).SignIn(id, loginServer, "")
	sync.RUnlock()
	if !errors.Is(err, errSignInCanceled) || !strings.Contains(err.Error(), "revoke it there") {
		t.Fatal(err)
	}
	stored("old-token")

	// The sync ends shortly after the approval.
	verified = 0
	f.polls.Store(0)
	f.onVerify = func() {
		if verified++; verified == 2 {
			sync.RUnlock()
		}
	}
	if err := (Service{}).SignIn(id, loginServer, ""); err != nil || verified != 2 {
		t.Fatal(err, verified)
	}
	stored("new-token")
}

// The server hands the password out once: a cancel that comes after it must not lose it.
func TestBrowserSignInKeepsPasswordAfterCancel(t *testing.T) {
	f := newFakeLogin(t)
	verified := 0
	f.onVerify = func() {
		if verified++; verified == 1 {
			(Service{}).SignInCancel()
		}
	}
	if err := (Service{}).SignIn("", loginServer, ""); err != nil || verified != 2 {
		t.Fatal(err, verified)
	}
	as := savedAccounts(t)
	if len(as) != 1 {
		t.Fatal(as)
	}
	defer deleteCredential(as[0].ID)
	if password, err := loadCredential(as[0].ID); err != nil || string(password) != "new-token" {
		t.Fatalf("stored %q: %v", password, err)
	}
}

func TestBrowserSignInRefusesForeignAddresses(t *testing.T) {
	for _, bad := range []string{
		"https://evil.example.org/x",
		"http://files.example.org/x",
		"https://files.example.org:8443/x",
		"https://files.example.org@evil.example.org/x",
		"file:///etc/passwd",
		"/relative",
	} {
		for _, field := range []string{"login", "endpoint"} {
			f := newFakeLogin(t)
			if field == "login" {
				f.login = bad
			} else {
				f.endpoint = bad
			}
			err := (Service{}).SignIn("", loginServer, "")
			if err == nil || !strings.Contains(err.Error(), "app password") || len(f.opened) != 0 || f.polls.Load() != 0 || len(savedAccounts(t)) != 0 {
				t.Errorf("%s %q: %v, opened %v, %d polls", field, bad, err, f.opened, f.polls.Load())
			}
		}
	}
}

func TestBrowserSignInStops(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*fakeLogin)
		want  string
	}{
		"no sign-in":   {func(f *fakeLogin) { f.start = 404 }, "use an app password"},
		"not allowed":  {func(f *fakeLogin) { f.start = 405 }, "use an app password"},
		"busy":         {func(f *fakeLogin) { f.start = 429 }, "try again later"},
		"redirect":     {func(f *fakeLogin) { f.start = 302 }, "cannot start"},
		"poll refused": {func(f *fakeLogin) { f.poll = 403 }, "sign-in failed"},
		"poll busy":    {func(f *fakeLogin) { f.poll = 429 }, "try again later"},
		"expired":      {func(f *fakeLogin) { f.poll, loginFlowTTL = 404, 20*time.Millisecond }, "expired"},
		"no browser":   {func(f *fakeLogin) { f.openErr = errors.New("no browser") }, "/login/v2/flow/abc"},
	} {
		f := newFakeLogin(t)
		c.setup(f)
		err := (Service{}).SignIn("", loginServer, "")
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "secret-poll") || len(savedAccounts(t)) != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestBrowserSignInCancel(t *testing.T) {
	f := newFakeLogin(t)
	f.poll = 404
	opened := make(chan struct{}, 2)
	f.onOpen = func() { opened <- struct{}{} }
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- (Service{}).SignIn("", loginServer, "") }()
	<-opened
	// A new sign-in cancels the old one.
	go func() { second <- (Service{}).SignIn("", loginServer, "") }()
	if err := <-first; !errors.Is(err, errSignInCanceled) {
		t.Fatal(err)
	}
	<-opened
	(Service{}).SignInCancel()
	if err := <-second; !errors.Is(err, errSignInCanceled) {
		t.Fatal(err)
	}
	if len(savedAccounts(t)) != 0 {
		t.Fatal("account saved")
	}
}
