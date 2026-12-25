package client

import (
	"context"
	"net/http"
	"testing"
)

// goFileServer ignores case at login and answers with the stored user name.
func TestSaveAccountTakesServerSpelling(t *testing.T) {
	old := davClient
	t.Cleanup(func() { davClient = old })
	for _, c := range []struct{ typed, href, want string }{
		{"Alice", "/remote.php/dav/files/alice/", "alice"},
		{"Ann Lee@X", "https://files.example.org/remote.php/dav/files/ann%20lee@x", "ann lee@x"},
		{"Alice", "/remote.php/dav/files/bob/", "Alice"},
		{"Alice", "/other/dav/files/alice/", "Alice"},
		{"Alice", "./", "Alice"},
	} {
		isolateConfig(t)
		davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(207)
			w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>` + c.href + `</href></response></multistatus>`))
		})}
		ctx := context.Background()
		if err := addAccount(ctx, "https://files.example.org", c.typed, "secret"); err != nil {
			t.Fatal(err)
		}
		as, err := accounts(ctx)
		if err != nil || len(as) != 1 {
			t.Fatal(as, err)
		}
		if as[0].Username != c.want {
			t.Errorf("%q with href %q: saved %q, want %q", c.typed, c.href, as[0].Username, c.want)
		}
		if err := deleteCredential(as[0].ID); err != nil {
			t.Fatal(err)
		}
	}
}
