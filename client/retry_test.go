package client

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSyncRetriesWhileServerIsDown(t *testing.T) {
	isolateConfig(t)
	ctx := context.Background()
	old, oldBase := davClient, cliRetryBase
	defer func() { davClient, cliRetryBase = old, oldBase }()
	cliRetryBase = time.Millisecond
	propfinds, down := 0, false
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		if down {
			propfinds++
		}
		if down && propfinds <= 3 {
			w.WriteHeader(503) // server restarting
			return
		}
		w.WriteHeader(207)
		w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>./</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response></multistatus>`))
	})}
	if err := addAccount(ctx, "https://files.example.org", "test", "secret"); err != nil {
		t.Fatal(err)
	}
	as, _ := accounts(ctx)
	defer deleteCredential(as[0].ID)
	if err := addMapping(ctx, as[0].ID, "test", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ms, _ := mappings(ctx)
	down = true
	res, err := syncOneMapping(ctx, ms[0], as, syncOptions{}, nil)
	if err != nil || strings.HasPrefix(res.Message, syncFailedPrefix) {
		t.Fatalf("sync failed instead of retrying: %+v %v", res, err)
	}
	if propfinds <= 3 {
		t.Fatalf("no retry happened: %d requests", propfinds)
	}
}

func TestGatewayStatusesAreConnectionLoss(t *testing.T) {
	for _, code := range []int{502, 503, 504} {
		if !isConnectionLoss(statusError("GET", "u", &http.Response{StatusCode: code, Status: "x"})) {
			t.Errorf("%d not retryable", code)
		}
	}
	if isConnectionLoss(statusError("GET", "u", &http.Response{StatusCode: 403, Status: "x"})) {
		t.Error("403 must not retry")
	}
}
