package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"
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
		if certError(err) != nil {
			return err // the server did answer
		}
		return fmt.Errorf("%w: %w", errUnreachable, err)
	}
	res.Body.Close()
	return nil
}

// maxServerRetry caps the backoff between retries of a folder that lost the server.
const maxServerRetry = 30 * time.Minute

// errServerDown marks a 502, 503 or 504 answer: the server or its proxy is restarting or overloaded.
var errServerDown = errors.New("server temporarily unavailable")

// statusErr is an answer with an unexpected HTTP status.
type statusErr struct {
	what, target, status string
	code                 int
}

// statusError turns an unexpected HTTP status into an error. Gateway and unavailable statuses
// are retryable; the rest are real failures.
func statusError(what, target string, res *http.Response) error {
	return &statusErr{what, target, res.Status, res.StatusCode}
}

func (e *statusErr) Error() string { return fmt.Sprintf("%s %s: %s", e.what, e.target, e.status) }

func (e *statusErr) Unwrap() error {
	switch e.code {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return errServerDown
	}
	return nil
}

// isConnectionLoss reports errors that mean the connection dropped, so the folder should retry.
func isConnectionLoss(err error) bool {
	if certError(err) != nil {
		return false // trying again does not help
	}
	var urlErr *url.Error
	return errors.Is(err, errUnreachable) || errors.Is(err, errServerDown) || errors.Is(err, errStalled) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &urlErr)
}

// certError returns why the certificate of the server is not accepted, or nil.
func certError(err error) error {
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return cert.Err
	}
	return nil
}

// shortCause names why the connection was lost, without the URL and the addresses, which make the status too long.
func shortCause(err error) string {
	var errno syscall.Errno
	var dns *net.DNSError
	var network net.Error
	var request *url.Error
	switch {
	case errors.As(err, &errno):
		return errno.Error()
	case errors.As(err, &dns):
		return dns.Err
	case errors.As(err, &network) && network.Timeout():
		return "no answer in time"
	case errors.As(err, &request):
		return reasonFor(request.Err)
	}
	return reasonFor(err)
}

// netReader reads an answer. A failed read gets the type that the client uses for all its other errors,
// so a connection that drops in the middle of an answer is a connection loss too.
type netReader struct {
	r      io.Reader
	target string
}

func (n netReader) Read(p []byte) (int, error) {
	count, err := n.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = &url.Error{Op: "Read", URL: n.target, Err: err}
	}
	return count, err
}

// scheduleRetry queues the folder again after a backoff that doubles per failure (2, 4, 8 ... 30 min).
// It returns the delay so the UI can show it.
func scheduleRetry(id string) time.Duration {
	desktop.backoff.Lock()
	defer desktop.backoff.Unlock()
	if desktop.backoff.failures == nil {
		desktop.backoff.failures, desktop.backoff.timers = map[string]int{}, map[string]*time.Timer{}
	}
	n := desktop.backoff.failures[id]
	desktop.backoff.failures[id] = n + 1
	delay := serverReachRetry
	for i := 0; i < n && delay < maxServerRetry; i++ {
		delay *= 2
	}
	delay = min(delay, maxServerRetry)
	if old := desktop.backoff.timers[id]; old != nil {
		old.Stop() // a run that started for another reason failed too; one retry is enough
	}
	desktop.backoff.timers[id] = time.AfterFunc(delay, func() { syncMappingByID(id) })
	return delay
}

// clearBackoff resets the failure count after a successful sync and drops the pending retry.
func clearBackoff(id string) {
	desktop.backoff.Lock()
	defer desktop.backoff.Unlock()
	if timer := desktop.backoff.timers[id]; timer != nil {
		timer.Stop()
	}
	delete(desktop.backoff.timers, id)
	delete(desktop.backoff.failures, id)
}
