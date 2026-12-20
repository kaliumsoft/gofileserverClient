package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// errUnreachable means the server did not answer: no route, refused, DNS, or timeout.
// HTTP status errors are not unreachable; the normal sync path reports them.
var errUnreachable = errors.New("server unreachable")

// serverReachTimeout bounds the pre-sync probe so a dead server fails fast.
const serverReachTimeout = 10 * time.Second

// serverReachRetry is how long an unreachable folder waits before trying again.
const serverReachRetry = 2 * time.Minute

// checkServer probes the folder with a depth-0 PROPFIND before any sync work.
func checkServer(ctx context.Context, a Account, pwd []byte, target string) error {
	probe, cancel := context.WithTimeout(ctx, serverReachTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probe, "PROPFIND", target, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(a.Username, string(pwd))
	req.Header.Set("Depth", "0")
	res, err := davClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", errUnreachable, err)
	}
	res.Body.Close()
	return nil
}

// maxServerRetry caps the backoff between retries of a folder that lost the server.
const maxServerRetry = 30 * time.Minute

var backoff = struct {
	sync.Mutex
	failures map[string]int
}{failures: map[string]int{}}

// errServerDown marks a 502, 503 or 504 answer: the server or its proxy is restarting or overloaded.
var errServerDown = errors.New("server temporarily unavailable")

// statusError turns an unexpected HTTP status into an error. Gateway and unavailable statuses
// are retryable; the rest are real failures.
func statusError(what, target string, res *http.Response) error {
	switch res.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fmt.Errorf("%w: %s %s: %s", errServerDown, what, target, res.Status)
	}
	return fmt.Errorf("%s %s: %s", what, target, res.Status)
}

// isConnectionLoss reports errors that mean the connection dropped, so the folder should retry.
func isConnectionLoss(err error) bool {
	var urlErr *url.Error
	return errors.Is(err, errUnreachable) || errors.Is(err, errServerDown) || errors.Is(err, errStalled) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &urlErr)
}

// scheduleRetry queues the folder again after a backoff that doubles per failure (2, 4, 8 ... 30 min).
// It returns the delay so the UI can show it.
func scheduleRetry(id string) time.Duration {
	backoff.Lock()
	n := backoff.failures[id]
	backoff.failures[id] = n + 1
	backoff.Unlock()
	delay := serverReachRetry
	for i := 0; i < n && delay < maxServerRetry; i++ {
		delay *= 2
	}
	delay = min(delay, maxServerRetry)
	time.AfterFunc(delay, func() { syncMappingByID(id) })
	return delay
}

// clearBackoff resets the failure count after a successful sync.
func clearBackoff(id string) {
	backoff.Lock()
	defer backoff.Unlock()
	delete(backoff.failures, id)
}
