package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo"
)

// SearchHit is a file or folder on the server with the searched text in its name.
type SearchHit struct {
	Name   string `json:"name"`
	Folder string `json:"folder"` // as the server describes it, for example "in Docs"
	URL    string `json:"url"`    // the server's web page for it
	Local  string `json:"local"`  // its copy in a sync folder, "" when there is none
}

type SearchPage struct {
	Hits []SearchHit `json:"hits"`
	Next int         `json:"next"` // the cursor of the next page, 0 on the last one
}

// Search asks the server of one account through Nextcloud's search API, which is optional: sync does not need it.
func (Service) Search(accountID, term string, cursor int) (SearchPage, error) {
	page := SearchPage{Hits: []SearchHit{}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	all, err := accounts(ctx)
	if err != nil {
		return page, err
	}
	i := slices.IndexFunc(all, func(a Account) bool { return a.ID == accountID })
	if i < 0 {
		return page, errors.New("account does not exist")
	}
	account := all[i]
	folders, err := mappings(ctx)
	if err != nil {
		return page, err
	}
	root, err := remoteFolderURL(account, "")
	if err != nil {
		return page, err
	}
	server, err := url.Parse(account.Server)
	if err != nil {
		return page, err
	}
	pwd, err := loadCredential(account.ID)
	if err != nil {
		return page, err
	}
	defer clear(pwd)
	target := server.JoinPath("ocs/v2.php/search/providers/files/search")
	target.RawQuery = url.Values{"format": {"json"}, "term": {term}, "limit": {"25"}, "cursor": {strconv.Itoa(cursor)}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return page, err
	}
	req.SetBasicAuth(account.Username, string(pwd))
	req.Header.Set("OCS-APIRequest", "true")
	res, err := davClient.Do(req)
	if err != nil {
		return page, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return page, errors.New("this server does not offer file search")
	}
	if res.StatusCode != http.StatusOK {
		return page, statusError("search", account.Server, res)
	}
	var answer struct {
		OCS struct {
			Data struct {
				IsPaginated bool
				Cursor      int
				Entries     []struct {
					Title, Subline, ResourceURL string
					Attributes                  struct{ Path string }
				}
			}
		}
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&answer); err != nil {
		return page, fmt.Errorf("the server's search answer is not readable: %w", err)
	}
	data := answer.OCS.Data
	for _, e := range data.Entries {
		hit := SearchHit{Name: e.Title, Folder: e.Subline, Local: localCopy(folders, root, e.Attributes.Path)}
		if link, err := server.Parse(e.ResourceURL); err == nil && (link.Scheme == "https" || link.Scheme == "http") {
			hit.URL = link.String()
		}
		page.Hits = append(page.Hits, hit)
	}
	if data.IsPaginated && len(data.Entries) > 0 { // Nextcloud also sends a cursor after its last page
		page.Next = data.Cursor
	}
	return page, nil
}

// localCopy returns where one of the sync folders has the server's file p, such as "/Docs/plan.txt". root is the URL of "/".
func localCopy(folders []Mapping, root, p string) string {
	for _, m := range folders {
		remote, err := url.PathUnescape(strings.TrimPrefix(m.Remote, root)) // "/Docs", or "" for the whole account
		rel, ok := strings.CutPrefix(p+"/", remote+"/")
		rel = filepath.FromSlash(strings.TrimSuffix(rel, "/"))
		if err != nil || !ok || p == "" || (rel != "" && !filepath.IsLocal(rel)) {
			continue
		}
		local := filepath.Join(m.Local, rel)
		if _, err := os.Lstat(local); err == nil {
			return local
		}
	}
	return ""
}

// ShowLocalFile selects a file or folder of a sync folder in the file manager. It never opens the file itself.
func (Service) ShowLocalFile(file string) error {
	folders, err := mappings(context.Background())
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(folders, func(m Mapping) bool { return within(m.Local, file) }) {
		return fmt.Errorf("not in a sync folder: %s", file)
	}
	if _, err := os.Lstat(file); err != nil {
		return err
	}
	mygo.Shell.ShowItemInFolder(file)
	return nil
}
