package client

// Browser sign-in with Nextcloud's Login Flow v2, which goFileServer also serves:
// the user approves in the browser and the server hands out a new app password.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

var (
	// openBrowser shows the approval page; tests replace it and the two times.
	openBrowser       = mygo.Shell.OpenExternal
	loginPollInterval = 2 * time.Second
	loginFlowTTL      = 20 * time.Minute // how long servers keep a flow
)

var errSignInCanceled = errors.New("sign-in canceled")

// signingIn cancels the running browser sign-in; only one runs at a time.
var signingIn struct {
	sync.Mutex
	cancel context.CancelFunc
}

// startSignIn cancels the running sign-in and returns the context of a new one.
func startSignIn() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	signingIn.Lock()
	defer signingIn.Unlock()
	if signingIn.cancel != nil {
		signingIn.cancel()
	}
	signingIn.cancel = cancel
	return ctx, cancel
}

func cancelSignIn() {
	signingIn.Lock()
	defer signingIn.Unlock()
	if signingIn.cancel != nil {
		signingIn.cancel()
	}
}

// browserSignIn adds an account, or renews the password of account id, through the browser.
func browserSignIn(ctx context.Context, id, server string, alias *string) error {
	u, err := serverURL(server)
	if err != nil {
		return err
	}
	base := strings.TrimRight(u.String(), "/")
	var old Account
	if id != "" {
		all, err := accounts(ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(all, func(a Account) bool { return a.ID == id })
		if i < 0 {
			return errors.New("account does not exist")
		}
		if old = all[i]; old.Server != base {
			return errors.New("browser sign-in only renews the password of this server; to change the server, use an app password")
		}
		// Saving is refused while a sync runs on this server: say so before the user approves anything.
		lock := serverLock(old.Server)
		if !lock.TryLock() {
			return errSyncRunning
		}
		lock.Unlock()
	}

	var flow struct {
		Poll struct {
			Token    string `json:"token"`
			Endpoint string `json:"endpoint"`
		} `json:"poll"`
		Login string `json:"login"`
	}
	status, err := loginPost(ctx, base+"/index.php/login/v2", signInAgent(), nil, &flow)
	switch {
	case ctx.Err() != nil:
		return errSignInCanceled
	case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
		return fmt.Errorf("this server has no browser sign-in; use an app password instead: %w", err)
	case status == http.StatusTooManyRequests:
		return fmt.Errorf("too many sign-ins were started; try again later: %w", err)
	case err != nil:
		return fmt.Errorf("cannot start the browser sign-in: %w", err)
	}
	// Both addresses come from the server: never open or send the token anywhere else.
	login, loginOK := sameOrigin(u, flow.Login)
	endpoint, endpointOK := sameOrigin(u, flow.Poll.Endpoint)
	if !loginOK || !endpointOK || flow.Poll.Token == "" {
		return errors.New("the server answered with a sign-in address that is not on " + u.Scheme + "://" + u.Host + "; use an app password instead")
	}
	if err := openBrowser(login); err != nil {
		return fmt.Errorf("cannot open the browser at %s; use an app password instead: %w", login, err)
	}

	var result struct {
		LoginName   string `json:"loginName"`
		AppPassword string `json:"appPassword"`
	}
	wait, stop := context.WithTimeout(ctx, loginFlowTTL)
	defer stop()
	for {
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return errSignInCanceled
			}
			return errors.New("the sign-in expired; start it again")
		case <-time.After(loginPollInterval):
		}
		status, err := loginPost(wait, endpoint, "", url.Values{"token": {flow.Poll.Token}}, &result)
		if status == http.StatusOK {
			if err != nil { // the password is handed out once, so polling again cannot help
				return fmt.Errorf("unreadable answer to the sign-in; start it again: %w", err)
			}
			break
		}
		// No status is a network error, 404 means not approved yet.
		if status == 0 || status == http.StatusNotFound || status >= 500 {
			continue
		}
		if status == http.StatusTooManyRequests {
			return fmt.Errorf("too many requests; try again later: %w", err)
		}
		return fmt.Errorf("browser sign-in failed: %w", err)
	}
	// An empty password would make saveAccount keep the old one and report success.
	if result.LoginName == "" || strings.TrimSpace(result.AppPassword) == "" {
		return errors.New("the server sent no user name or app password")
	}
	username := result.LoginName
	if id != "" {
		// Another user name would make saveAccount reset the sync history of the folders.
		if !strings.EqualFold(username, old.Username) {
			return fmt.Errorf("you signed in as %q, but this account belongs to %q; nothing was saved", username, old.Username)
		}
		username = old.Username
	}
	// The server hands the password out once, so wait for a sync that started meanwhile.
	deadline := time.Now().Add(time.Minute)
	for {
		err = saveAccount(ctx, id, base, username, result.AppPassword, alias)
		if ctx.Err() != nil || !errors.Is(err, errSyncRunning) || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(loginPollInterval):
		}
	}
	if err != nil && ctx.Err() != nil {
		// A cancel must not lose the password: try once more without it.
		last, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		if err = saveAccount(last, id, base, username, result.AppPassword, alias); err != nil {
			err = fmt.Errorf("%w: %w", errSignInCanceled, err)
		}
	}
	if err != nil {
		return fmt.Errorf("the server issued an app password that was not saved; revoke it there: %w", err)
	}
	return nil
}

// loginPost sends one request of the flow and decodes a 200 answer into out.
// The status is 0 when there was no answer. davClient follows no redirects.
func loginPost(ctx context.Context, target, agent string, form url.Values, out any) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if agent != "" {
		req.Header.Set("User-Agent", agent)
	}
	res, err := davClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, statusError("POST", target, res)
	}
	if err = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(out); err != nil {
		err = fmt.Errorf("decode server answer: %w", err)
	}
	return res.StatusCode, err
}

// sameOrigin reports whether raw has the scheme, host and port of server, and returns it re-encoded.
func sameOrigin(server *url.URL, raw string) (string, bool) {
	u, err := url.Parse(raw)
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "http" {
			return "80"
		}
		return "443"
	}
	if err != nil || u.User != nil || u.Scheme != server.Scheme || !strings.EqualFold(u.Hostname(), server.Hostname()) || port(u) != port(server) {
		return "", false
	}
	return u.String(), true
}

// signInAgent names this computer: the server shows it on the approval page and names the app password after it.
func signInAgent() string {
	host, _ := os.Hostname()
	host = strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return -1
		}
		return r
	}, host)
	return "GoFileServer Sync (" + host + ")"
}
