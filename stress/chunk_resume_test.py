#!/usr/bin/env python3
"""Can a chunked upload (server protocol v2) be resumed after a drop?

  --phase interrupt : MKCOL upload dir, PUT the first --upto chunks, then stop (simulated drop).
  --phase resume    : PROPFIND the same upload dir, re-PUT only missing or wrong-size chunks,
                      MOVE .file to the final path, then verify the final file fingerprint.

The id is written to --state so the resume phase finds the same upload.
Stdlib only, reuses sync_fuzz helpers. Password from env GFS_PASSWORD.
"""
import argparse, base64, http.client, os, sys, urllib.parse
import xml.etree.ElementTree as ET
from sync_fuzz import Dav, gen_read, fp_from, MB

DAV_NS = "{DAV:}"


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--host", default="files.example.org:18080")
    p.add_argument("--user", default="test1")
    p.add_argument("--dest", required=True, help="final path under the user's files, e.g. fuzzresume/a.iso")
    p.add_argument("--size-mb", type=int, default=512)
    p.add_argument("--chunk-mb", type=int, default=64)
    p.add_argument("--seed", type=int, default=99)
    p.add_argument("--phase", choices=["interrupt", "resume"], required=True)
    p.add_argument("--upto", type=int, default=4, help="chunks to send before the drop (interrupt phase)")
    p.add_argument("--state", required=True)
    a = p.parse_args()
    pw = os.environ["GFS_PASSWORD"]
    size, ch = a.size_mb * MB, a.chunk_mb * MB
    n = (size + ch - 1) // ch
    up = Dav(f"http://{a.host}/remote.php/dav/uploads/{a.user}", a.user, pw)

    def chunk_len(i):
        return min(ch, size - i * ch)

    if a.phase == "interrupt":
        uid = os.urandom(6).hex()
        up.mkcol(f"/{uid}")
        for i in range(min(a.upto, n)):
            data = gen_read(a.seed, i * ch, chunk_len(i))
            up.put(f"/{uid}/{i:08d}", __import__("io").BytesIO(data), len(data))
            print(f"sent chunk {i} ({len(data)} bytes)", flush=True)
        with open(a.state, "w") as f:
            f.write(uid)
        print(f"DROP simulated after {min(a.upto, n)} of {n} chunks; id {uid}")
        return 0

    uid = open(a.state).read().strip()
    # PROPFIND lists what the server kept.
    st, body = up.req("PROPFIND", f"/{uid}", headers={"Depth": "1"})
    if st != 207:
        sys.exit(f"PROPFIND upload dir: {st}")
    have = {}
    for resp in ET.fromstring(body).iter(DAV_NS + "response"):
        href = urllib.parse.unquote(resp.findtext(DAV_NS + "href") or "").rstrip("/")
        name = href.rsplit("/", 1)[-1]
        cl = resp.find(f".//{DAV_NS}getcontentlength")
        if name and name[0].isdigit() and cl is not None:
            have[int(name)] = int(cl.text)
    print(f"server kept {len(have)} chunk(s): {sorted(have)}")
    for i in range(n):
        if have.get(i) == chunk_len(i):
            continue
        data = gen_read(a.seed, i * ch, chunk_len(i))
        up.put(f"/{uid}/{i:08d}", __import__("io").BytesIO(data), len(data))
        print(f"re-sent chunk {i}", flush=True)
    # Commit: MOVE .file to the files endpoint, with OC-Total-Length.
    dest = f"http://{a.host}/remote.php/dav/files/{a.user}/" + urllib.parse.quote(a.dest.lstrip("/"))
    conn = http.client.HTTPConnection(a.host, timeout=600)
    conn.request("MOVE", f"/remote.php/dav/uploads/{a.user}/{uid}/.file",
                 headers={"Authorization": up.auth, "Destination": dest,
                          "OC-Total-Length": str(size), "Overwrite": "T"})
    r = conn.getresponse()
    msg = r.read()
    conn.close()
    if r.status not in (200, 201, 204):
        sys.exit(f"MOVE .file: {r.status} {msg[:200]!r}")
    print(f"committed {a.dest} ({r.status})")
    # Verify the committed file.
    files = Dav(f"http://{a.host}/remote.php/dav/files/{a.user}", a.user, pw)
    got = fp_from(files.size_of("/" + a.dest.lstrip("/")),
                  lambda o, k: files.read_at("/" + a.dest.lstrip("/"), o, k))
    want = fp_from(size, lambda o, k: gen_read(a.seed, o, k))
    print("VERIFY OK" if got == want else f"VERIFY FAILED got={got[:16]} want={want[:16]}")
    return 0 if got == want else 1


if __name__ == "__main__":
    sys.exit(main())
