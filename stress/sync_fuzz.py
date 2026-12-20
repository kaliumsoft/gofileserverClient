#!/usr/bin/env python3
"""Model-based sync fuzzer for gofileserver-sync.

Random edits on the local folder and directly on WebDAV, then a real CLI
`sync`, then an oracle check: local tree, server tree and the model must
agree on every file's fingerprint. Stops at the first mismatch and dumps evidence.

Fingerprint: files up to SMALL get a full SHA-256. Bigger files get SHA-256
over size plus four 1 MiB samples (start, 1/3, 2/3, end), read by Range GET
on the server. Big-file checks catch truncation and most corruption, not every
single-byte change.

Big files are generated from a seed and streamed, never held in memory.

Each path is touched on one side only per round. A remote delete or remote
move leaves the local copy in place as a conflict (the client's behaviour);
the oracle expects that and checks the local copy is intact.

Stdlib only. Password comes from env GFS_PASSWORD, never argv.
"""
import argparse, base64, hashlib, http.client, io, json, os, pwd, random, signal
import shutil, sqlite3, subprocess, sys, time, urllib.parse
import xml.etree.ElementTree as ET

DAV_NS = "{DAV:}"
MB = 1024 * 1024
SMALL = 8 * MB
SAMPLE = MB


STALL_TRIES = 8
STALL_WAIT = 60
STALLS = []  # (time, what) recorded server stalls, written to out dir


def retry_stall(what, fn):
    """Server stalls are recorded and retried, not treated as data failures."""
    for i in range(STALL_TRIES):
        try:
            return fn()
        except (TimeoutError, ConnectionError, http.client.HTTPException, OSError) as e:
            STALLS.append((time.strftime("%H:%M:%S"), what, f"try {i + 1}", type(e).__name__))
            print(f"stall during {what} (try {i + 1}): {type(e).__name__}; waiting {STALL_WAIT}s", flush=True)
            time.sleep(STALL_WAIT)
    raise RuntimeError(f"server still stalled during {what} after {STALL_TRIES} tries")


class Dav:
    def __init__(self, base, user, password):
        u = urllib.parse.urlsplit(base)
        self.scheme, self.host = u.scheme, u.netloc
        self.prefix = u.path.rstrip("/")
        self.auth = "Basic " + base64.b64encode(f"{user}:{password}".encode()).decode()

    def _conn(self, timeout=300):
        cls = http.client.HTTPSConnection if self.scheme == "https" else http.client.HTTPConnection
        return cls(self.host, timeout=timeout)

    def url(self, path):
        return self.prefix + urllib.parse.quote(path)

    def req(self, method, path, body=None, headers=None):
        conn = self._conn()
        h = {"Authorization": self.auth}
        h.update(headers or {})
        conn.request(method, self.url(path), body=body, headers=h)
        r = conn.getresponse()
        data = r.read()
        conn.close()
        return r.status, data

    def put(self, path, body, size):
        """Stream body (bytes-like or object with read(n)) of known size. Restarts from zero on stall."""
        def attempt():
            if hasattr(body, "pos"):
                body.pos = 0
            elif hasattr(body, "seek"):
                body.seek(0)
            return self._put(path, body, size)
        return retry_stall("PUT " + path, attempt)

    def _put(self, path, body, size):
        conn = self._conn(timeout=600)
        conn.request("PUT", self.url(path), body=body,
                     headers={"Authorization": self.auth, "Content-Length": str(size)})
        r = conn.getresponse()
        data = r.read()
        conn.close()
        if r.status not in (200, 201, 204):
            raise RuntimeError(f"PUT {path}: {r.status} {data[:200]!r}")

    def mkcol(self, path):
        st, body = self.req("MKCOL", path)
        if st not in (200, 201):
            raise RuntimeError(f"MKCOL {path}: {st} {body[:200]!r}")

    def delete(self, path):
        st, body = self.req("DELETE", path)
        if st not in (200, 204):
            raise RuntimeError(f"DELETE {path}: {st} {body[:200]!r}")

    def move(self, src, dst):
        dest = f"{self.scheme}://{self.host}{self.url(dst)}"
        st, body = self.req("MOVE", src, headers={"Destination": dest, "Overwrite": "F"})
        if st not in (200, 201, 204):
            raise RuntimeError(f"MOVE {src} -> {dst}: {st} {body[:200]!r}")

    def read_at(self, path, off, n):
        return retry_stall("read", lambda: self._read_at(path, off, n))

    def _read_at(self, path, off, n):
        st, body = self.req("GET", path, headers={"Range": f"bytes={off}-{off + n - 1}"})
        if st not in (200, 206) or len(body) != n:
            raise RuntimeError(f"GET {path} range {off}+{n}: {st} got {len(body)}")
        return body

    def size_of(self, path):
        return retry_stall("size", lambda: self._size_of(path))

    def _size_of(self, path):
        conn = self._conn()
        conn.request("HEAD", self.url(path), headers={"Authorization": self.auth})
        r = conn.getresponse()
        r.read()
        conn.close()
        if r.status != 200:
            raise RuntimeError(f"HEAD {path}: {r.status}")
        return int(r.getheader("Content-Length"))

    def exists(self, path):
        st, _ = self.req("PROPFIND", path, headers={"Depth": "0"})
        return st in (200, 207)

    def walk(self, root):
        return retry_stall("walk", lambda: self._walk(root))

    def _walk(self, root):
        """Return {relpath: 'file'|'dir'} under root, depth-one recursion like the client."""
        out, todo = {}, [root]
        while todo:
            cur = todo.pop()
            st, body = self.req("PROPFIND", cur, headers={"Depth": "1"})
            if st != 207:
                raise RuntimeError(f"PROPFIND {cur}: {st}")
            for resp in ET.fromstring(body).iter(DAV_NS + "response"):
                href = urllib.parse.unquote(resp.findtext(DAV_NS + "href") or "")
                if href.startswith(self.prefix):
                    href = href[len(self.prefix):]
                rel = href.strip("/")
                if rel == "" or rel == cur.strip("/"):
                    continue
                if resp.find(f".//{DAV_NS}collection") is not None:
                    out[rel] = "dir"
                    todo.append("/" + rel)
                else:
                    out[rel] = "file"
        return out


# ---- content and fingerprints --------------------------------------------

_BLOCKS = {}


def gen_block(seed):
    if seed not in _BLOCKS:
        _BLOCKS.clear()  # keep one block at a time
        _BLOCKS[seed] = random.Random(seed).randbytes(MB)
    return _BLOCKS[seed]


def gen_read(seed, off, n):
    """Bytes [off, off+n) of the generated file for seed."""
    out = bytearray()
    data = gen_block(seed)
    pos, end = off, off + n
    while pos < end:
        blk, within = divmod(pos, MB)
        take = min(MB - within, end - pos)
        k = blk & 0xFF
        table = bytes(x ^ k for x in range(256))
        out += data[within:within + take].translate(table)
        pos += take
    return bytes(out)


class GenReader:
    def __init__(self, seed, size):
        self.seed, self.size, self.pos = seed, size, 0

    def read(self, n=-1):
        if self.pos >= self.size:
            return b""
        if n < 0 or n > self.size - self.pos:
            n = self.size - self.pos
        n = min(n, 4 * MB)
        data = gen_read(self.seed, self.pos, n)
        self.pos += n
        return data


def fp_from(size, read_at):
    """Fingerprint of a file of given size; read_at(off, n) -> bytes."""
    h = hashlib.sha256()
    h.update(str(size).encode() + b"\n")
    if size <= SMALL:
        h.update(read_at(0, size))
    else:
        for off in (0, size // 3, 2 * size // 3, size - SAMPLE):
            h.update(read_at(off, SAMPLE))
    return h.hexdigest()


def local_read_at(path):
    def f(off, n):
        with open(path, "rb") as fh:
            fh.seek(off)
            return fh.read(n)
    return f


def local_tree(root):
    files, dirs = {}, set()
    for dp, dn, fn in os.walk(root):
        for d in dn:
            dirs.add(os.path.relpath(os.path.join(dp, d), root).replace(os.sep, "/"))
        for f in fn:
            p = os.path.join(dp, f)
            rel = os.path.relpath(p, root).replace(os.sep, "/")
            files[rel] = fp_from(os.path.getsize(p), local_read_at(p))
    return files, dirs


class Fuzzer:
    NAMES = ["a", "b", "c", "Ünï", "with space", "x.y.z", "dup", "UP", "up", "deep"]

    def __init__(self, a):
        self.a = a
        self.rnd = random.Random(a.seed)
        self.files = {}     # rel -> expected fingerprint
        self.kept = set()   # remote-deleted or remote-moved; local copy kept, server absent
        self.big_sizes = [int(x) << 30 for x in a.big_gb.split(",") if x.strip()]
        self.big_n = 0
        self.dav = Dav(a.dav, a.user, os.environ["GFS_PASSWORD"])
        self.rremote = a.remote.strip("/")
        self.local = os.path.abspath(a.local)
        self.touched = set()
        self.log = open(os.path.join(a.out, "rounds.tsv"), "a")

    # ---- helpers -------------------------------------------------------
    def dirs(self):
        out = set()
        for p in self.files:
            parts = p.split("/")[:-1]
            for i in range(1, len(parts) + 1):
                out.add("/".join(parts[:i]))
        return out

    def rand_dir(self):
        depth = self.rnd.randint(0, 2)
        return "/".join(self.rnd.choice(self.NAMES) for _ in range(depth))

    def rand_name(self):
        return f"{self.rnd.choice(self.NAMES)}{self.rnd.randint(0, 40)}.bin"

    def rand_small(self):
        r = self.rnd.random()
        if r < 0.05:
            return b""
        if r < 0.15:
            return b"same-content"
        return os.urandom(self.rnd.randint(1, self.a.max_bytes))

    def claim(self, *paths):
        for p in paths:
            for t in self.touched:
                if p == t or p.startswith(t + "/") or t.startswith(p + "/"):
                    return False
        self.touched.update(paths)
        return True

    def side(self):
        return self.rnd.choice(["L", "R"])

    def lpath(self, rel):
        return os.path.join(self.local, *rel.split("/"))

    def rpath(self, rel):
        return "/" + self.rremote + "/" + rel

    def ensure_remote_dirs(self, rel):
        parts = rel.split("/")[:-1]
        for i in range(1, len(parts) + 1):
            d = self.rpath("/".join(parts[:i]))
            if not self.dav.exists(d):
                self.dav.mkcol(d)

    def ensure_local_dir(self, rel):
        os.makedirs(os.path.dirname(self.lpath(rel)), exist_ok=True)

    def pick(self):
        cands = sorted(p for p in self.files if p not in self.kept)
        return self.rnd.choice(cands) if cands else None

    # ---- operations ----------------------------------------------------
    def write_content(self, side, rel, data=None, gen=None):
        """Write bytes (data) or generated content (gen=(seed,size)) to side; return fingerprint."""
        if data is not None:
            size = len(data)
            read_at = lambda o, n: data[o:o + n]
        else:
            seed, size = gen
            read_at = lambda o, n: gen_read(seed, o, n)
        if side == "L":
            self.ensure_local_dir(rel)
            with open(self.lpath(rel), "wb") as f:
                if data is not None:
                    f.write(data)
                else:
                    r = GenReader(*gen)
                    for chunk in iter(lambda: r.read(4 * MB), b""):
                        f.write(chunk)
        else:
            self.ensure_remote_dirs(rel)
            body = io.BytesIO(data) if data is not None else GenReader(*gen)
            self.dav.put(self.rpath(rel), body, size)
        return fp_from(size, read_at)

    def op_add(self):
        rel = ((self.rand_dir() + "/") if self.rnd.random() < 0.7 else "") + self.rand_name()
        rel = rel.lstrip("/")
        if rel in self.files or not self.claim(rel):
            return None
        self.files[rel] = self.write_content(self.side(), rel, data=self.rand_small())
        return f"add {rel}"

    def op_add_big(self):
        if not self.big_sizes:
            return None
        size = self.big_sizes.pop(0)
        self.big_n += 1
        rel = f"iso/image-{self.big_n:02d}-{size >> 30}G.iso"
        if not self.claim(rel):
            return None
        seed = self.a.seed * 1000 + self.big_n
        side = self.side()
        t0 = time.time()
        self.files[rel] = self.write_content(side, rel, gen=(seed, size))
        return f"add-big {rel} {size >> 30}G ({side}, {time.time() - t0:.0f}s)"

    def op_modify(self):
        rel = self.pick()
        if not rel or not self.claim(rel):
            return None
        self.files[rel] = self.write_content(self.side(), rel, data=self.rand_small())
        return f"modify {rel}"

    def op_delete_file(self):
        rel = self.pick()
        if not rel or not self.claim(rel):
            return None
        if self.side() == "L":
            os.remove(self.lpath(rel))
            del self.files[rel]
            return f"delete {rel} (local)"
        self.dav.delete(self.rpath(rel))
        self.kept.add(rel)
        return f"delete {rel} (remote; local kept as conflict)"

    def op_delete_dir(self):
        dirs = sorted(self.dirs())
        if not dirs:
            return None
        d = self.rnd.choice(dirs)
        if any(k.startswith(d + "/") for k in self.kept) or not self.claim(d):
            return None
        side = self.side()
        if side == "L":
            shutil.rmtree(self.lpath(d))
        else:
            self.dav.delete(self.rpath(d))
        for p in [p for p in self.files if p.startswith(d + "/")]:
            if side == "L":
                del self.files[p]
            else:
                self.kept.add(p)
        return f"delete-dir {d} ({side})"

    def op_move(self, is_dir):
        if is_dir:
            dirs = sorted(self.dirs())
            if not dirs:
                return None
            src = self.rnd.choice(dirs)
        else:
            src = self.pick()
            if not src:
                return None
        dst_dir = self.rand_dir()
        name = (self.rnd.choice(self.NAMES) + str(self.rnd.randint(0, 9))) if is_dir else os.path.basename(src)
        dst = (dst_dir + "/" if dst_dir else "") + name
        if any(k == src or k.startswith(src + "/") for k in self.kept):
            return None
        if dst == src or dst.startswith(src + "/") or dst in self.files or dst in self.dirs():
            return None
        if not self.claim(src, dst):
            return None
        side = self.side()
        if side == "L":
            self.ensure_local_dir(dst)
            os.rename(self.lpath(src), self.lpath(dst))
        else:
            self.ensure_remote_dirs(dst)
            self.dav.move(self.rpath(src), self.rpath(dst))
        moved = {}
        for p in list(self.files):
            if p == src or p.startswith(src + "/"):
                moved[dst + p[len(src):]] = self.files[p]
                if side == "L":
                    del self.files[p]
                else:
                    self.kept.add(p)
        self.files.update(moved)
        return f"move{'-dir' if is_dir else ''} {src} -> {dst} ({side})"

    OPS = [
        (30, "op_add"), (15, "op_modify"), (12, "op_delete_file"),
        (5, "op_delete_dir"), (12, "op_move_file"), (6, "op_move_dir"),
    ]

    def random_op(self):
        if self.big_sizes and self.rnd.random() < self.a.big_prob:
            return self.op_add_big()
        total = sum(w for w, _ in self.OPS)
        x = self.rnd.uniform(0, total)
        for w, name in self.OPS:
            x -= w
            if x <= 0:
                break
        if name == "op_move_file":
            return self.op_move(False)
        if name == "op_move_dir":
            return self.op_move(True)
        return getattr(self, name)()

    # ---- sync and verify -----------------------------------------------
    def cli_env(self):
        env = dict(os.environ)
        env["HOME"] = self.a.home
        return env

    def sync(self, kill_after=None):
        import threading
        stop = threading.Event()
        watch = []

        def watcher():
            while not stop.wait(2):
                for dp, _, fn in os.walk(self.local):
                    for f in fn:
                        if f.startswith(".gfsync-"):
                            try:
                                watch.append(f"{time.strftime('%H:%M:%S')}\t{os.path.relpath(os.path.join(dp, f), self.local)}\t{os.path.getsize(os.path.join(dp, f))}")
                            except OSError:
                                pass
        t = threading.Thread(target=watcher, daemon=True)
        t.start()
        try:
            return self._sync(kill_after)
        finally:
            stop.set()
            t.join()
            if watch:
                with open(os.path.join(self.a.out, "temp-watch.tsv"), "a") as fh:
                    fh.write("\n".join(watch) + "\n")

    def _sync(self, kill_after=None):
        cmd = [self.a.cli, "sync", "--mapping", self.a.mapping, "--verbose"]
        if kill_after is not None:
            p = subprocess.Popen(cmd, env=self.cli_env(), stdout=subprocess.PIPE,
                                 stderr=subprocess.STDOUT, text=True)
            time.sleep(kill_after)
            if p.poll() is None:
                p.send_signal(signal.SIGKILL)
            out, _ = p.communicate()
            return p.returncode, out  # -SIGKILL only if the kill landed; otherwise the real exit status
        r = subprocess.run(cmd, env=self.cli_env(), stdout=subprocess.PIPE,
                           stderr=subprocess.STDOUT, text=True, timeout=self.a.sync_timeout)
        return r.returncode, r.stdout

    def verify(self):
        lf, _ = local_tree(self.local)
        rtree = self.dav.walk("/" + self.rremote)
        rf = {}
        for rel, kind in rtree.items():
            if kind != "file":
                continue
            key = rel[len(self.rremote) + 1:] if rel.startswith(self.rremote + "/") else rel
            size = self.dav.size_of("/" + rel)
            rf[key] = fp_from(size, lambda o, n, r=rel: self.dav.read_at("/" + r, o, n))
        problems = []
        for p in sorted(set(self.files) | set(lf) | set(rf)):
            if p in self.kept:
                if lf.get(p) != self.files[p]:
                    problems.append(f"LOCAL {'MISSING' if p not in lf else 'WRONG'} {p} (kept)")
                if p in rf:
                    problems.append(f"REMOTE RESURRECTED {p} (kept)")
                continue
            exp = self.files.get(p)
            if exp is None:
                problems.append(f"EXTRA {p} local={p in lf} remote={p in rf}")
            elif lf.get(p) != exp:
                problems.append(f"LOCAL {'MISSING' if p not in lf else 'WRONG'} {p}")
            elif rf.get(p) != exp:
                problems.append(f"REMOTE {'MISSING' if p not in rf else 'WRONG'} {p}")
        return problems

    def temp_leftovers(self):
        out = []
        for dp, _, fn in os.walk(self.local):
            for f in fn:
                if f.endswith((".part", ".tmp", ".partial")) or ".sync-" in f:
                    out.append(os.path.relpath(os.path.join(dp, f), self.local))
        return out

    def dump(self, rnd_no, problems, ops, rc, out):
        d = os.path.join(self.a.out, f"fail-round{rnd_no}")
        os.makedirs(d, exist_ok=True)
        with open(os.path.join(d, "problems.txt"), "w") as f:
            f.write("\n".join(problems) + "\n")
        with open(os.path.join(d, "ops.txt"), "w") as f:
            f.write("\n".join(ops) + "\n")
        with open(os.path.join(d, "sync-output.txt"), "w") as f:
            f.write(f"rc={rc}\n{out}")
        with open(os.path.join(d, "model.json"), "w") as f:
            json.dump({"files": self.files, "kept": sorted(self.kept)}, f, indent=1, sort_keys=True)
        src = os.path.join(self.a.home, ".config", "gofileserver-sync", "mappings", self.a.mapping + ".sqlite3")
        if os.path.exists(src):
            s = sqlite3.connect(src)
            t = sqlite3.connect(os.path.join(d, "mapping.sqlite3"))
            s.backup(t)
            t.close()
            s.close()
        print(f"FAIL round {rnd_no}: {len(problems)} problem(s), evidence in {d}", flush=True)

    def run(self):
        if self.dav.walk("/" + self.rremote) or local_tree(self.local)[0]:
            sys.exit("refusing: remote or local folder is not empty; run with --setup-only on fresh folders")
        ok_rounds = 0
        for rnd_no in range(1, self.a.rounds + 1):
            self.touched = set()
            ops = []
            for _ in range(self.a.ops):
                r = self.random_op()
                if r:
                    ops.append(r)
            kill = None
            if self.rnd.random() < self.a.kill_prob:
                kill = self.rnd.uniform(0.2, 6.0)
            t0 = time.time()
            rc, out = self.sync(kill_after=kill)
            if kill is not None:
                if rc == -signal.SIGKILL:
                    ops.append(f"killed-sync after {kill:.1f}s")
                    rc, out = self.sync()
                else:
                    # The sync ended before the kill: no interruption happened, and its result stands.
                    ops.append(f"sync finished before kill at {kill:.1f}s (rc={rc})")
            elapsed = time.time() - t0
            problems = self.verify()
            leftovers = self.temp_leftovers()
            if leftovers:
                problems.append("TEMP LEFTOVERS " + ", ".join(leftovers[:20]))
            rc2, out2 = self.sync()
            problems += [f"IDEMPOTENCE {p}" for p in self.verify()]
            status = "ok" if not problems and rc == 0 and rc2 == 0 else "FAIL"
            local_gib = sum(os.path.getsize(self.lpath(p)) for p in self.files
                            if os.path.exists(self.lpath(p))) / (1 << 30)
            if STALLS:
                with open(os.path.join(self.a.out, "stalls.tsv"), "a") as fh:
                    for row in STALLS:
                        fh.write("\t".join(row) + "\n")
                STALLS.clear()
            self.log.write(f"{rnd_no}\t{len(ops)}\t{rc}\t{rc2}\t{elapsed:.1f}\t{len(self.files)}\t{local_gib:.2f}\t{status}\n")
            self.log.flush()
            if status != "ok":
                if rc != 0 or rc2 != 0:
                    problems.insert(0, f"CLI rc={rc} second_rc={rc2}")
                self.dump(rnd_no, problems, ops, rc, out + "\n--- second run ---\n" + out2)
                return 1
            ok_rounds += 1
            print(f"round {rnd_no} ok ({len(ops)} ops, {len(self.files)} files, {local_gib:.1f} GiB local)", flush=True)
        print(f"PASS {ok_rounds} rounds, seed {self.a.seed}")
        return 0


def setup(a):
    dav = Dav(a.dav, a.user, os.environ["GFS_PASSWORD"])
    root = "/" + a.remote.strip("/")
    if dav.exists(root):
        sys.exit(f"refusing: remote folder {root} already exists")
    parts = root.strip("/").split("/")
    for i in range(1, len(parts) + 1):
        p = "/" + "/".join(parts[:i])
        if not dav.exists(p):
            dav.mkcol(p)
    if os.path.exists(a.local) and os.listdir(a.local):
        sys.exit(f"refusing: local folder {a.local} is not empty")
    os.makedirs(a.local, exist_ok=True)
    print(f"created remote {root} and local {a.local}")


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--dav", required=True, help="WebDAV user folder URL, e.g. http://HOST:PORT/remote.php/dav/files/USER")
    p.add_argument("--user", required=True)
    p.add_argument("--remote", required=True, help="fresh folder under the user folder, e.g. fuzz/run1")
    p.add_argument("--local", required=True, help="local folder the mapping points at (must be empty)")
    p.add_argument("--cli", required=True, help="path to gofileserver-sync binary")
    p.add_argument("--mapping", required=True, help="mapping ID for --remote <-> --local in the isolated HOME")
    p.add_argument("--home", required=True, help="isolated HOME for the CLI; never the real HOME")
    p.add_argument("--out", required=True, help="evidence and log directory")
    p.add_argument("--rounds", type=int, default=200)
    p.add_argument("--ops", type=int, default=8)
    p.add_argument("--seed", type=int, default=1)
    p.add_argument("--max-bytes", type=int, default=256 * 1024)
    p.add_argument("--big-gb", default="", help="comma list of big ISO sizes in GiB, e.g. 10,10,20")
    p.add_argument("--big-prob", type=float, default=0.3, help="chance an op slot adds the next big ISO while any remain")
    p.add_argument("--kill-prob", type=float, default=0.1, help="chance a round kills sync mid-run")
    p.add_argument("--sync-timeout", type=int, default=7200, help="seconds before one CLI sync is killed")
    p.add_argument("--setup-only", action="store_true", help="create remote and local folders, then exit")
    a = p.parse_args()
    if not os.environ.get("GFS_PASSWORD"):
        sys.exit("set GFS_PASSWORD")
    if os.path.realpath(a.home) == os.path.realpath(pwd.getpwuid(os.getuid()).pw_dir):
        sys.exit("refusing: --home must not be the real HOME")
    if a.setup_only:
        return setup(a) or 0
    os.makedirs(a.out, exist_ok=True)
    return Fuzzer(a).run()


if __name__ == "__main__":
    sys.exit(main())
