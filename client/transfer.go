package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type progressReader struct {
	r     io.Reader
	n     int64
	total int64
	cb    func(int64, int64, bool)
	touch func()
	short error        // replaces io.EOF when the data ends before total
	check func() error // runs when all of total has arrived; on an error the last bytes are not handed over
}

// stallTimeout cancels a transfer that moves no bytes for this long.
var stallTimeout = 2 * time.Minute

// errStalled marks a transfer cancelled by the stall timer.
var errStalled = errors.New("transfer stalled")

// stallGuard returns a context that is cancelled after stallTimeout without progress.
// touch restarts the timer with the time allowed until the next progress; done releases it.
func stallGuard(parent context.Context) (ctx context.Context, touch func(time.Duration), done func()) {
	ctx, cancel := context.WithCancel(parent)
	timer := time.AfterFunc(stallTimeout, cancel)
	return ctx, func(limit time.Duration) { timer.Reset(limit) }, func() { timer.Stop(); cancel() }
}

// stalled turns a cancellation caused by the stall timer into a readable error.
func stalled(err error, parent, guard context.Context) error {
	if err != nil && guard.Err() != nil && parent.Err() == nil {
		return fmt.Errorf("%w: no data or answer from the server in time", errStalled)
	}
	return err
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	if n > 0 && r.check != nil && r.n >= r.total {
		if e := r.check(); e != nil {
			return 0, e
		}
	}
	if n > 0 && r.touch != nil {
		r.touch()
	}
	if n > 0 && r.cb != nil {
		r.cb(r.n, r.total, false)
	}
	if errors.Is(err, io.EOF) && r.short != nil && r.n < r.total {
		err = r.short
	}
	return n, err
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for value := n / unit; value >= unit; value /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// downloadWorkers files of at most smallDownload bytes download at once, larger ones and those of unknown size one by one.
// Small files mostly wait for answers, large ones for bandwidth, and a weak connection that drops would lose four
// half-finished large files at once, so that no run would get further.
const downloadWorkers = 4

var smallDownload int64 = 8 << 20 // a variable so tests can use small files

// pendingDownload is a file that the run has decided to download to path, over what before describes.
type pendingDownload struct {
	rel, path string
	r         remoteFile
	before    fileSnap
}

// fetchRemote writes the file's bytes to dst and returns the date the server has for it, zero when it sends none.
func fetchRemote(parent context.Context, c *http.Client, a Account, pwd []byte, remote, etag string, dst io.Writer, progress func(int64, int64, bool)) (time.Time, error) {
	ctx, touch, done := stallGuard(parent)
	defer done()
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, remote, nil)
	if e != nil {
		return time.Time{}, e
	}
	req.SetBasicAuth(a.Username, string(pwd))
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	res, e := c.Do(req)
	if e != nil {
		return time.Time{}, stalled(e, parent, ctx)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusPreconditionFailed {
		return time.Time{}, errPrecondition
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return time.Time{}, statusError("GET", remote, res)
	}
	reader := &progressReader{r: netReader{res.Body, remote}, total: res.ContentLength, cb: progress, touch: func() { touch(stallTimeout) }}
	_, e = io.Copy(dst, reader)
	if progress != nil {
		progress(reader.n, reader.total, true)
	}
	modified, _ := http.ParseTime(res.Header.Get("Last-Modified"))
	return modified, stalled(e, parent, ctx)
}

// tempPrefix marks the client's own partial downloads. Sync never uploads or downloads such names.
const tempPrefix = ".gfsync-"

func isTempName(rel string) bool {
	return strings.HasPrefix(path.Base(filepath.ToSlash(rel)), tempPrefix)
}

// errLocalChanged means the local file changed while it uploaded or while its replacement downloaded.
var errLocalChanged = errors.New("local file changed during the transfer")

// fileSnap records what a destination looked like when the sync decided to replace it.
type fileSnap struct {
	exists bool
	size   int64
	mtime  int64
}

// fileStat is a file's hash and the size and time it had then. While both still match, the hash is still right.
type fileStat struct {
	size  int64
	mtime int64
	hash  string
}

func snapOf(p string) (fileSnap, error) {
	info, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return fileSnap{}, nil
	}
	if err != nil {
		return fileSnap{}, err
	}
	return fileSnap{true, info.Size(), info.ModTime().UnixNano()}, nil
}

// renameMu lets one download at a time check and replace its file: a disk may take two names for one file that foldName keeps apart.
var renameMu sync.Mutex

// download fetches into a temp file and renames it over local. When before is set, the rename
// happens only if local still matches it; otherwise the temp file is dropped and errLocalChanged
// returned, leaving both versions intact (local on disk, remote on the server).
// The file gets the server's date and keeps the permissions of the file it replaces.
// It returns the hash of the bytes received.
func download(ctx context.Context, c *http.Client, a Account, pwd []byte, remote, local, etag string, before *fileSnap, progress func(int64, int64, bool)) (fileStat, error) {
	if e := os.MkdirAll(filepath.Dir(local), 0700); e != nil {
		return fileStat{}, e
	}
	f, e := os.CreateTemp(filepath.Dir(local), tempPrefix+"*")
	if e != nil {
		return fileStat{}, e
	}
	name := f.Name()
	defer os.Remove(name)
	digest := sha256.New()
	modified, e := fetchRemote(ctx, c, a, pwd, remote, etag, io.MultiWriter(f, digest), progress)
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return fileStat{}, e
	}
	if ce != nil {
		return fileStat{}, ce
	}
	if ctx.Err() != nil {
		return fileStat{}, ctx.Err()
	}
	// Best effort: a file system that keeps no dates or permissions still gets the content.
	if !modified.IsZero() {
		_ = os.Chtimes(name, time.Time{}, modified)
	}
	if replaced, err := os.Stat(local); err == nil {
		_ = os.Chmod(name, replaced.Mode().Perm())
	}
	info, e := os.Stat(name)
	if e != nil {
		return fileStat{}, e
	}
	renameMu.Lock()
	defer renameMu.Unlock()
	if before != nil {
		now, err := snapOf(local)
		if err != nil {
			return fileStat{}, err
		}
		if now != *before {
			return fileStat{}, errLocalChanged
		}
	}
	// shortcut: a write landing between this check and the rename is still lost; close it with a cross-process lock plus renameat2(RENAME_NOREPLACE) if that ever matters.
	err := os.Rename(name, local)
	if err != nil {
		err = fmt.Errorf("replace local file with download: %w", err)
	}
	return fileStat{info.Size(), info.ModTime().UnixNano(), hex.EncodeToString(digest.Sum(nil))}, err
}

// errHashOutdated means the file no longer has the hash that was announced for it.
var errHashOutdated = errors.New("local file changed after it was hashed")

// emptyHash is the SHA256 of no bytes.
var emptyHash = fmt.Sprintf("%x", sha256.Sum256(nil))

// upload sends the file and returns the ETag from the PUT response and the hash of the bytes sent.
// Both describe exactly the version the server stored, so the baseline cannot name another writer's version.
// sum is the SHA256 the file is expected to have. It goes along as OC-Checksum, which Nextcloud stores without a check and
// other clients then verify, so a file with other bytes is never sent completely with it. Such a file is sent once more
// without the header, so that one that is written all the time still uploads.
func upload(parent context.Context, c *http.Client, a Account, pwd []byte, remote, local, etag, sum string, progress func(int64, int64, bool)) (string, fileStat, error) {
	newETag, sent, err := put(parent, c, a, pwd, remote, local, etag, sum, progress)
	if errors.Is(err, errHashOutdated) {
		return put(parent, c, a, pwd, remote, local, etag, "", progress)
	}
	return newETag, sent, err
}

// put is one attempt of upload. Without sum it sends no checksum.
func put(parent context.Context, c *http.Client, a Account, pwd []byte, remote, local, etag, sum string, progress func(int64, int64, bool)) (string, fileStat, error) {
	f, e := os.Open(local)
	if e != nil {
		return "", fileStat{}, e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return "", fileStat{}, e
	}
	// An empty body has no last bytes to hold back.
	if info.Size() == 0 && sum != "" && sum != emptyHash {
		return "", fileStat{}, errHashOutdated
	}
	ctx, touch, done := stallGuard(parent)
	defer done()
	digest := sha256.New()
	// Only the announced size: what another program appends meanwhile goes with the next sync.
	reader := &progressReader{r: io.TeeReader(io.LimitReader(f, info.Size()), digest), total: info.Size(), cb: progress, short: errLocalChanged}
	var outdated atomic.Bool // the transport reads the body on its own goroutine
	if sum != "" {
		reader.check = func() error {
			if hex.EncodeToString(digest.Sum(nil)) == sum {
				return nil
			}
			outdated.Store(true)
			return errHashOutdated
		}
	}
	reader.touch = func() {
		limit := stallTimeout
		if reader.n >= info.Size() {
			// All sent, but the server may still check and copy the file. Allow for a slow disk: 4 MiB per second.
			limit += time.Duration(info.Size()>>22) * time.Second
		}
		touch(limit)
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPut, remote, io.NopCloser(reader))
	if e != nil {
		return "", fileStat{}, e
	}
	req.SetBasicAuth(a.Username, string(pwd))
	req.ContentLength = info.Size()
	if sum != "" {
		req.Header.Set("OC-Checksum", "SHA256:"+sum)
	}
	if modified := info.ModTime().Unix(); modified > 0 {
		req.Header.Set("X-OC-MTime", strconv.FormatInt(modified, 10))
	}
	if etag == "*" {
		req.Header.Set("If-None-Match", "*")
	} else if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	res, e := c.Do(req)
	if outdated.Load() {
		// The last bytes were held back, so whatever came back is about an unfinished upload.
		if e == nil {
			res.Body.Close()
		}
		return "", fileStat{}, errHashOutdated
	}
	if e != nil {
		// A file that cannot be read or that got shorter also breaks the request, but the connection is fine.
		var unreadable *os.PathError
		if errors.As(e, &unreadable) {
			return "", fileStat{}, unreadable
		}
		if errors.Is(e, errLocalChanged) {
			return "", fileStat{}, errLocalChanged
		}
		return "", fileStat{}, stalled(e, parent, ctx)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusPreconditionFailed {
		return "", fileStat{}, errPrecondition
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", fileStat{}, statusError("PUT", remote, res)
	}
	if reader.n != info.Size() {
		return "", fileStat{}, errLocalChanged
	}
	if progress != nil {
		progress(reader.n, reader.total, true)
	}
	newETag := res.Header.Get("ETag")
	if newETag == "" {
		// shortcut: a server that omits the PUT ETag gets a separate HEAD, which can name another writer's version; upgrade by requiring the header.
		if newETag, e = head(ctx, c, a, pwd, remote); e != nil {
			return "", fileStat{}, e
		}
	}
	return newETag, fileStat{info.Size(), info.ModTime().UnixNano(), hex.EncodeToString(digest.Sum(nil))}, nil
}
