package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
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
	for _, key := range []string{"XDG_CONFIG_HOME", "APPDATA", "LOCALAPPDATA", "HOME", "USERPROFILE"} {
		t.Setenv(key, dir)
	}
}
