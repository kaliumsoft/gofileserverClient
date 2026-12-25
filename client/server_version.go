package client

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
)

// ServerVersion is what the server of one account says it runs.
type ServerVersion struct {
	AccountID string `json:"accountId"`
	Version   string `json:"version"` // the text to show, "" after an error
	Error     string `json:"error"`
}

// serverVersionTimeout limits all requests for one account. Tests shorten it.
var serverVersionTimeout = 10 * time.Second

// ServerVersions asks the servers of all accounts at once. A server that fails is reported in its own entry.
func (Service) ServerVersions() ([]ServerVersion, error) {
	all, err := accounts(context.Background())
	if err != nil {
		return nil, err
	}
	out := make([]ServerVersion, len(all))
	var wg sync.WaitGroup
	for i, account := range all {
		wg.Go(func() {
			out[i].AccountID = account.ID
			version, err := serverVersion(account)
			if err != nil {
				out[i].Error = shortCause(err)
				return
			}
			out[i].Version = version
		})
	}
	wg.Wait()
	return out, nil
}

// serverVersion asks goFileServer's version endpoints and, when a server has neither, status.php.
func serverVersion(account Account) (string, error) {
	server, err := url.Parse(account.Server)
	if err != nil {
		return "", err
	}
	// Without a password only the public status.php is asked.
	pwd, credentialErr := loadCredential(account.ID)
	defer clear(pwd)
	ctx, cancel := context.WithTimeout(context.Background(), serverVersionTimeout)
	defer cancel()
	request := func(path string) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, server.JoinPath(path).String(), nil)
	}
	if credentialErr == nil {
		// The second address is the only one goFileServer 1.0.3 has.
		for _, path := range []string{"api/sync/v1/version", "ocs/v2.php/apps/gofileserver/version"} {
			req, err := request(path)
			if err != nil {
				return "", err
			}
			req.SetBasicAuth(account.Username, string(pwd))
			req.Header.Set("OCS-APIRequest", "true")
			req.Header.Set("Accept", "application/json")
			var answer struct {
				Product, Version string
				OCS              struct {
					Data struct{ Product, Version string }
				}
			}
			if err := askVersion(req, &answer); err != nil {
				return "", err
			}
			product := serverText(cmp.Or(answer.Product, answer.OCS.Data.Product))
			version := serverText(cmp.Or(answer.Version, answer.OCS.Data.Version))
			if product != "" && version != "" {
				return product + " " + version, nil
			}
		}
	}
	req, err := request("status.php")
	if err != nil {
		return "", err
	}
	var status struct{ ProductName, VersionString string }
	if err := askVersion(req, &status); err != nil {
		return "", err
	}
	product, version := serverText(status.ProductName), serverText(status.VersionString)
	if product == "" || version == "" {
		return "", errors.New("the server did not say its version")
	}
	// Not "is": older goFileServer imitates Nextcloud here.
	return "Reports itself as " + product + " " + version, nil
}

// askVersion reads a small JSON answer into out. It fails only when the server does not answer;
// an unusable answer leaves out empty.
func askVersion(req *http.Request, out any) error {
	// davClient refuses redirects, so the password never follows one.
	res, err := davClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		_ = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
	}
	return nil
}

// serverText makes text from a server safe to show: printable characters only, at most 100.
func serverText(s string) string {
	r := []rune(strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)))
	return string(r[:min(len(r), 100)])
}
