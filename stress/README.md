# Sync fuzzer

`sync_fuzz.py` runs random local and WebDAV edits, then a real `gofileserver-sync sync`,
then checks that local files, server files and the model all agree by SHA-256.
It also runs a second sync and checks nothing changes (idempotence). About 10% of
rounds kill the CLI mid-sync with SIGKILL, then require recovery.

It stops at the first mismatch and writes evidence to `--out/fail-roundN/`:
`problems.txt`, `ops.txt`, `sync-output.txt`, `model.json`, `mapping.sqlite3` (backup copy).

## Safety

- Use a dedicated test account and a fresh remote folder (`--remote fuzz/RUN`). Setup refuses an existing folder.
- Use an isolated `--home` (never the real HOME). The CLI keeps its config under `$HOME/.config/gofileserver-sync`.
- Do not point it at a mapping in use by the desktop app or another run. 
- Password only via env `GFS_PASSWORD`.

## Run on the VM

```sh
# 1. isolated config + account + mapping (once)
export HOME=/home/USER/fuzz-home GFS_PASSWORD='…'
mkdir -p $HOME
gofileserver-sync add-account http://files.example.org:18080 USER      # password from stdin
python3 sync_fuzz.py --dav http://files.example.org:18080/remote.php/dav/files/USER --user USER \
  --remote fuzz/run1 --local $HOME/fuzz-local --cli ./gofileserver-sync \
  --mapping X --home $HOME --out $HOME/fuzz-out --setup-only
gofileserver-sync add-mapping ACCOUNT_ID fuzz/run1 $HOME/fuzz-local    # note MAPPING_ID

# 2. run (same args, real mapping ID)
python3 sync_fuzz.py --dav http://files.example.org:18080/remote.php/dav/files/USER --user USER \
  --remote fuzz/run1 --local $HOME/fuzz-local --cli ./gofileserver-sync \
  --mapping MAPPING_ID --home $HOME --out $HOME/fuzz-out \
  --rounds 300 --ops 8 --seed 1 --kill-prob 0.1
```

Vary `--seed` for new sequences. Failures reproduce by op sequence, not by timing,
so rerun the same seed and compare `ops.txt`.

## Limits

- Only single-side edits per path per round. No conflict cases yet.
- Does not cover WebDAV-side interruptions, server restarts, or the desktop queue.
- Files are at most `--max-bytes` (256 KiB default); not a large-file test.
- Untested against a live server as of writing; only compiled.
