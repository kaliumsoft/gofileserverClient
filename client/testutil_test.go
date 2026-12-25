package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/egoist/mygo"
)

// mockDAV serves WebDAV responses from a handler, without a network.
type mockDAV http.HandlerFunc

func (handler mockDAV) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	w := httptest.NewRecorder()
	handler(w, req)
	return w.Result(), nil
}

// isolateConfig points every platform's config and home lookup at a fresh directory.
func isolateConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	mygo.App.SetPath(mygo.PathUserData, filepath.Join(dir, appConfigName))
	for _, key := range []string{"XDG_CONFIG_HOME", "APPDATA", "LOCALAPPDATA", "HOME", "USERPROFILE"} {
		// A Mac finds the keychain with the passwords through HOME.
		if key != "HOME" || runtime.GOOS != "darwin" {
			t.Setenv(key, dir)
		}
	}
}

// addAccount saves a new account without an alias.
func addAccount(ctx context.Context, server, username, password string) error {
	return saveAccount(ctx, "", server, username, password, nil)
}
