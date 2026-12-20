package main

import (
	"fmt"
	"io"
	"net/url"
	"testing"
	"time"
)

func TestScheduleRetryBacksOff(t *testing.T) {
	const id = "backoff-test"
	defer clearBackoff(id)
	want := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i, w := range want {
		if got := scheduleRetry(id); got != w {
			t.Fatalf("attempt %d: delay %s, want %s", i+1, got, w)
		}
	}
	clearBackoff(id)
	if got := scheduleRetry(id); got != 2*time.Minute {
		t.Fatalf("after success: delay %s, want 2m0s", got)
	}
}

func TestIsConnectionLoss(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"unreachable": {fmt.Errorf("%w: refused", errUnreachable), true},
		"stalled":     {fmt.Errorf("%w: no data", errStalled), true},
		"eof":         {io.ErrUnexpectedEOF, true},
		"url error":   {&url.Error{Op: "Get", URL: "x", Err: io.EOF}, true},
		"other":       {fmt.Errorf("PUT x: 500 Internal Server Error"), false},
	}
	for name, c := range cases {
		if got := isConnectionLoss(c.err); got != c.want {
			t.Errorf("%s: isConnectionLoss = %v, want %v", name, got, c.want)
		}
	}
}
