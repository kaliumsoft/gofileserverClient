package client

import (
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// downBytes and upBytes count every HTTP byte: headers, bodies, all methods.
var downBytes, upBytes atomic.Int64

// countingTransport counts wire bytes for all WebDAV requests through davClient.
type countingTransport struct{ base http.RoundTripper }

func (t countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	upBytes.Add(headerBytes(r.Method+" "+r.URL.RequestURI()+" HTTP/1.1", r.Header))
	if r.Body != nil && r.Body != http.NoBody {
		req.Body = &countingBody{ReadCloser: r.Body, n: &upBytes}
	}
	res, err := t.base.RoundTrip(req)
	if err != nil {
		return res, err
	}
	downBytes.Add(headerBytes(res.Proto+" "+res.Status, res.Header))
	res.Body = &countingBody{ReadCloser: res.Body, n: &downBytes}
	return res, nil
}

// headerBytes estimates header wire size: start line, "Name: value\r\n" per field, final CRLF.
func headerBytes(start string, h http.Header) int64 {
	n := int64(len(start) + 4)
	for k, vs := range h {
		for _, v := range vs {
			n += int64(len(k) + len(v) + 4)
		}
	}
	return n
}

// countingBody adds every byte read or written through it to n.
type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

// AppStats is the debug footer: app CPU, memory and transfer rates.
type AppStats struct {
	CPU    float64 `json:"cpu"`    // percent of one core, since last call
	MemMB  float64 `json:"memMB"`  // Go heap in use
	DownKB float64 `json:"downKB"` // KB/s received, since last call
	UpKB   float64 `json:"upKB"`   // KB/s sent, since last call
}

var statsMu sync.Mutex
var prevStats struct {
	at              time.Time
	ticks, down, up int64
}

// cpuTicks returns this process's user+system CPU time in clock ticks (Linux only; -1 elsewhere).
func cpuTicks() int64 {
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return -1
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+2:])
	if len(f) < 13 {
		return -1
	}
	u, _ := strconv.ParseInt(f[11], 10, 64)
	k, _ := strconv.ParseInt(f[12], 10, 64)
	return u + k
}

func (Service) Stats() AppStats {
	// Sampled before the lock: a slow /proc read must not hold up another caller.
	now := time.Now()
	ticks, down, up := cpuTicks(), downBytes.Load(), upBytes.Load()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	s := AppStats{MemMB: float64(m.Alloc) / (1 << 20)}
	statsMu.Lock()
	defer statsMu.Unlock()
	if sec := now.Sub(prevStats.at).Seconds(); !prevStats.at.IsZero() && sec > 0 {
		// shortcut: assumes 100 clock ticks per second (Linux default); upgrade to sysconf(_SC_CLK_TCK) if another platform matters.
		s.CPU = float64(ticks-prevStats.ticks) / 100 / sec * 100
		s.DownKB = float64(down-prevStats.down) / 1024 / sec
		s.UpKB = float64(up-prevStats.up) / 1024 / sec
	}
	if ticks < 0 {
		s.CPU = -1 // unknown: the page hides it
	}
	// A concurrent call may have stored a later sample already; keep that one.
	if now.After(prevStats.at) {
		prevStats.at, prevStats.ticks, prevStats.down, prevStats.up = now, ticks, down, up
	}
	return s
}
