What this repo does: GoFileServer Sync keeps local and WebDAV folders synchronized in both directions. The desktop app and CLI share credentials, settings, and SQLite sync history.

**Assumed load:** One desktop user, multiple accounts, concurrent servers, 100,000 files, multi-gigabyte transfers, interrupted connections, and edits from other devices.

**Audit result:** 20 findings. Several reproduced silent data loss. Six smaller findings omitted.

## Must fix

### 1. Re-enabling excluded files deletes server copies

`mapping_remove.go:89–105`, `sync.go:592–603`

- **What this is:** Users can exclude files and move their local copies to trash.
- **Problem:** Sync history survives. Re-enabling those files makes their missing local copies look like intentional deletions. Reproduced.
- **Fix:** Clear affected sync history before trashing excluded files. Serialize this operation with sync.
- **If we skip it:** Selecting files for download can permanently delete their server copies.

### 2. Downloads overwrite edits made during transfer

`sync.go:615–649,1041–1065`

- **What this is:** Downloads use temporary files before replacing local files.
- **Problem:** The client checks local changes before downloading, then replaces the destination without checking again. Reproduced.
- **Fix:** Recheck the destination immediately before replacement. Preserve both versions when it changed. Hash incoming bytes during transfer.
- **If we skip it:** Saving a document during download silently loses the edit.

### 3. Old conflict decisions can delete newer files

`resolve.go:31–68,95–123`, `sync.go:523–534`

- **What this is:** Conflict decisions wait for the next sync.
- **Problem:** Decisions contain only a path and action. Reproduced a decision made against server version two deleting version three.
- **Fix:** Store the reviewed server version and local fingerprint with each decision. Reject decisions when either changes.
- **If we skip it:** Users can overwrite or delete work they never reviewed.

### 4. Uploads record the wrong server version

`sync.go:676–683,887–894,1067–1105`, `resolve.go:125–139`

- **What this is:** The baseline records the last successfully synchronized file versions.
- **Problem:** The client discards the upload response's ETag, then requests the latest version separately. Another writer can change the file between requests. Reproduced.
- **Fix:** Return the ETag from `upload` directly. GoFileServer already supplies it. Record the hash of the uploaded bytes.
- **If we skip it:** Independent edits can appear synchronized and later be overwritten. Removing the extra request also speeds uploads.

### 5. Incomplete server listings trigger local deletion

`sync.go:420–447,690–755,986–1009`

- **What this is:** Missing remote files trigger local trash operations.
- **Problem:** Listing errors without properties are skipped. A remote folder replaced by a regular file also appears empty. Both cases reproduced.
- **Fix:** Validate the requested folder and each response's status before accepting a complete listing. Abort destructive reconciliation on uncertainty.
- **If we skip it:** A permission error or changed folder type can send an entire local tree to trash.

### 6. Excluding a parent can trash selected children

`mapping_remove.go:109–125`, `folder_selection.go:163–185`

- **What this is:** Folder selection supports including children beneath an excluded parent.
- **Problem:** Uncheck `album`, then check `album/keep`. The trash operation still targets all of `album`. Reproduced.
- **Fix:** Never trash an ancestor containing selected descendants. Evaluate the final exclusion rules before offering removal.
- **If we skip it:** Explicitly selected files disappear locally and may trigger finding 1.

### 7. Filesystem checks miss symbolic-link ancestors

`store.go:700–733`, `sync.go:703–741`, `mapping_remove.go:98–105`

- **What this is:** Path checks protect mapping boundaries and application data.
- **Problem:** Mapping validation checks the final directory. Remote deletion checks only the final file. An intermediate symbolic link can redirect operations outside the intended folder.
- **Fix:** Resolve existing ancestors during mapping validation. Apply the same containment checks before every file operation, including trash.
- **If we skip it:** Sync can modify unrelated files or include application data in a mapping.

### 8. Folder selection loses exclusions

`ui/main.js:598–609,660`, `folder_selection.go:96–108,135–185`

- **What this is:** The desktop converts checkbox selections into exclusion rules.
- **Problem:** Saving drops the `file` flag. Reopening marks every root file checked. Collapsing a folder discards unsaved child selections. Reproduced.
- **Fix:** Preserve `file`, calculate checked state from existing rules, and retain selections independently of visible rows.
- **If we skip it:** Saving unrelated changes can re-enable excluded files or exclude same-named files elsewhere.

### 9. Keep both can destroy another file or hang forever

`resolve.go:71–81,141–165`

- **What this is:** Keep both downloads a server copy and renames the local original.
- **Problem:** The fixed `.gfsync-incoming-` destination overwrites an existing sibling. Long filenames also make the copy-name search retry indefinitely. Both conditions verified.
- **Fix:** Use a unique temporary destination. Return unexpected filesystem errors immediately and reserve the copy name safely.
- **If we skip it:** Conflict recovery can lose an unrelated file or permanently block the queue.

### 10. Interrupted downloads become new uploads

`sync.go:789–835,1045–1051`

- **What this is:** Downloads create `.gfsync-*` temporary files beside their destination.
- **Problem:** A process kill leaves partial files behind. The next local scan treats them as ordinary files. Reproduced the resulting upload.
- **Fix:** Reserve the client's temporary filename pattern and exclude it from reconciliation. Recover or clean abandoned transfers safely.
- **If we skip it:** Partial files spread to the server and other devices.

### 11. Remote deletion conflicts cannot be resolved

`sync.go:523–534,690–755,825–832`

- **What this is:** Users choose which version survives a conflict.
- **Problem:** Decisions run only for paths still present remotely. A remotely deleted file stays unresolved, and one conflict gets counted twice. Reproduced.
- **Fix:** Apply decisions in the missing-remote branch. Process each conflict once and preserve its original reason.
- **If we skip it:** Users cannot restore their edited file through Keep local. Old decisions remain pending.

### 12. Reconnect overrides Ignore and duplicates queued jobs

`background.go:172–187`, `queue.go:120–148`

- **What this is:** Hourly checks and reconnects schedule reconciliation.
- **Problem:** `reconcileAll` overwrites existing states with `checking`. Reproduced an ignored folder becoming queued and two copies of one waiting job.
- **Fix:** Remove the unconditional status replacement. Let the queue own scheduling state and deduplicate by mapping ID.
- **If we skip it:** Ignored folders resume unexpectedly. Waiting folders run repeatedly.

### 13. Desktop and CLI can modify the same mapping concurrently

`sync.go:310–314`, `store.go:560–576`

- **What this is:** Locks prevent conflicting sync operations.
- **Problem:** Go mutexes protect only one process. A CLI sync and desktop sync can independently reconcile the same files and history.
- **Fix:** Acquire a cross-process lock per mapping before reconciliation and destructive mapping changes.
- **If we skip it:** One process can overwrite another's work or upload its temporary files.

### 14. Removing a stale mapping panics

`mapping_remove.go:20–46`

- **What this is:** Removing a mapping optionally trashes its local folder.
- **Problem:** If another action already removed the mapping, `ms[0]` accesses an empty list. Reproduced.
- **Fix:** Require exactly one mapping before proceeding. Check the deletion affected one row.
- **If we skip it:** A repeated removal can crash the operation.

### 15. Large directories exceed the listing limit

`sync.go:986–1009`

- **What this is:** Every directory listing has a fixed 16 MiB response limit.
- **Problem:** A generated 100,000-file listing occupied 21,700,188 bytes and failed with `unexpected EOF`.
- **Fix:** Decode WebDAV responses incrementally. Bound individual entries and report explicit resource-limit errors.
- **If we skip it:** A sufficiently large single directory cannot sync. Splitting files across directories currently avoids this limit.

### 16. Changing CPU settings during sync causes a data race

`cpu_limit.go:19–24,61–64`

- **What this is:** Hashing reads the configured CPU percentage while processing files.
- **Problem:** Settings write the same variable without synchronization. An additional race-detector test confirmed concurrent access.
- **Fix:** Use an atomic integer or read and write under the same lock.
- **If we skip it:** Runtime CPU changes remain unreliable, and concurrent access fails race detection.

## Should fix

### 17. Conflict actions hide which mapping they affect

`ui/main.js:369–405`

- **What this is:** The Messages tab groups conflicts by mapping and reason.
- **Problem:** The heading displays only the reason. Two accounts containing `Documents/report.pdf` can produce indistinguishable actions.
- **Fix:** Display the remote label and local root above each group. Make destructive outcomes explicit.
- **If we skip it:** Users can resolve conflicts against the wrong account, especially with bulk actions.

### 18. Windows tests cannot compile

`account_test.go:1–26`, `delete_paths_test.go:22`

- **What this is:** Multiple tests share a mock WebDAV transport.
- **Problem:** `mockDAV` lives in a Linux-only file. Windows test compilation failed in nine files.
- **Fix:** Move the shared mock into an unrestricted test file. Isolate test config directories correctly on each platform.
- **If we skip it:** Windows builds can ship without running the shared regression tests.

### 19. Stress tests claim interruptions that never happened

`stress/sync_fuzz.py:477–489,557–564`

- **What this is:** The stress harness kills sync processes to test recovery.
- **Problem:** It returns `-9` even when the process already finished. The caller records a successful interruption and discards the first result.
- **Fix:** Return the actual exit status. Record an interruption only when the process was killed. Preserve unexpected first-run failures.
- **If we skip it:** Passing stress runs can overstate crash recovery coverage.

## Nice to have

### 20. Pending sync bookkeeping has no consumer

`store.go:337–343,362–383`, `background.go:194–209`, `sync.go:357–359,901`

- **What this is:** The client writes pending markers into SQLite during sync and connection loss.
- **Problem:** Nothing calls `pendingMappings`. Startup and reconnect already reconcile every active mapping.
- **Fix:** Remove unused marker writes and readers while retaining migration compatibility. Keep the existing full reconciliation behavior.
- **If we skip it:** Every connection loss opens and writes mapping databases unnecessarily.

## Verification

| Check | Result |
|---|---|
| Existing Linux tests | 32 passed |
| Existing race suite | Passed |
| Shuffled race suite | Passed |
| Statement coverage | 55.8% |
| Go vet | Passed |
| JavaScript syntax | Passed |
| Python syntax | Passed |
| Linux build | Passed |
| Windows cross-build | Passed |
| Windows test compilation | Failed |
| Additional isolated regression checks | Reproduced data loss and concurrency bugs |

The existing Go suite never exercises `upload`, `head`, `SaveFolderSelection`, `TrashExcludedFolders`, or `reconcileAll`. Those gaps cover several of the highest-risk findings.

All additional tests ran outside the repository using temporary files and mock WebDAV responses. No repository code changed.

**Verdict:** Unsafe for unattended synchronization of irreplaceable files. Fix 1–7 first and add regression tests before enabling automatic destructive operations.

**Lean: -67 lines, -0 dependencies possible.** Conservative estimate from removing unused pending bookkeeping and redundant HEAD requests.

**Not checked:** Live WebDAV, native desktop interaction, actual OS trash, credential vault behavior across platforms, macOS builds, Windows runtime, or live stress tests.
