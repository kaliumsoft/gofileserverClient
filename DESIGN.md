---
name: GoFileServer Sync
description: A quiet desktop interface for safe GoFileServer folder sync.
colors:
  primary: "#92d8bd"
  accent-ink: "#10251e"
  neutral-bg: "#0b1017"
  neutral-text: "#e8edf5"
  muted: "#91a0b3"
  border: "#253142"
  conflict: "#f0b5a5"
typography:
  display:
    fontFamily: "ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, Segoe UI, sans-serif"
    fontSize: "clamp(34px, 6vw, 52px)"
    fontWeight: 400
    lineHeight: 1.04
    letterSpacing: "-.045em"
  title:
    fontFamily: "ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, Segoe UI, sans-serif"
    fontSize: "17px"
    fontWeight: 400
    letterSpacing: "-.015em"
  body:
    fontFamily: "ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, Segoe UI, sans-serif"
    fontSize: "16px"
    fontWeight: 400
  label:
    fontFamily: "ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, Segoe UI, sans-serif"
    fontSize: "12px"
    fontWeight: 600
rounded:
  control: "8px"
  panel: "14px"
spacing:
  compact: "8px"
  section-gap: "14px"
  panel-inset: "24px"
  page-gutter: "28px"
components:
  button-primary:
    backgroundColor: "{colors.primary}"
    textColor: "{colors.accent-ink}"
    rounded: "{rounded.control}"
    padding: "0 16px"
    height: "40px"
  button-secondary:
    backgroundColor: "#263444"
    textColor: "{colors.neutral-text}"
    rounded: "{rounded.control}"
    padding: "0 16px"
    height: "40px"
  field:
    backgroundColor: "#0c131d"
    textColor: "{colors.neutral-text}"
    rounded: "{rounded.control}"
    padding: "0 12px"
    height: "42px"
---

# Design System: GoFileServer Sync

## Summary

Cross-platform client for Windows, macOS, and Linux. Go owns sync, filesystem access, persistence, WebDAV, and the CLI. MyGo provides the desktop shell and typed Go-to-TypeScript IPC. The client supports multiple servers, multiple accounts, and multiple sync mappings per account.

Sync uses the server's existing WebDAV interface only. File search is optional and uses Nextcloud's search API (`/ocs/v2.php/search/providers/files/search`). No gRPC or other server API is required.

## Goals and decisions

- Sync files in both directions.
- Let users map a selected remote folder to any chosen local path.
- Sync the whole selected folder by default. Allow users to exclude individual files and folders.
- Watch local changes continuously and check the server hourly. Provide **Sync now**.
- Queue operations while offline and reconcile them after reconnect.
- On conflicting edits, preserve the local copy, leave the remote copy on the server, and report the conflict. Never silently overwrite either version.
- Propagate local deletion with WebDAV `DELETE`; the server owns remote trash behavior.
- When a remote file is deleted, move an unchanged matching local file to the operating system trash. Preserve and report a locally changed file.
- Store app passwords in the operating system credential vault. If unavailable, store them in a file that only the user can read.

## Architecture

```text
MyGo UI
  ├── Accounts, servers, sync mappings, exclusions
  ├── Status, conflicts, errors, Sync now
  └── Typed Go service boundary

Go sync engine
  ├── WebDAV client and authentication
  ├── Reconciliation and conflict detection
  ├── Local filesystem watcher and OS trash integration
  ├── Durable journal and per-file sync baseline
  └── Scheduler, retry queue, and connectivity recovery

GoFileServer
  └── Existing WebDAV endpoints
```

Keep the sync engine independent from MyGo UI types so it can be tested without launching a desktop shell. The UI sends user actions to Go services and subscribes to progress and state events; the engine remains the authority for sync status.

The CLI must call the same library code as the desktop app. Provide commands to list and add accounts, list and add mappings, run sync now, and show conflicts. Emit human-readable output by default and support JSON output for scripts. Never accept passwords as command-line arguments; prompt securely or read from standard input. Prefer the OS credential vault; when unavailable, store plaintext in an owner-only config file. CLI and desktop share the registry database, per-mapping databases, and credential references.

## Server interface and sync data

Use HTTP Basic authentication with username and app password. Discover the user's WebDAV root using the existing GoFileServer-compatible URL convention and allow server URL/path configuration.

Use `PROPFIND` to list each directory and read available metadata, including ETags, size, and modification time. GoFileServer rejects `Depth: infinity`, so walk trees one directory at a time. Use `GET` to download, `PUT` to upload, `MKCOL` to create directories, and `DELETE` to propagate local deletions. Use ETags and conditional requests (`If-Match` / `If-None-Match`) to detect races and prevent replacing a remote version that changed since it was read.

Persist a local baseline for each tracked path: remote ETag and metadata, local fingerprint and metadata, selection state, and last successful action. Keep pending operations durable across application restarts. Watcher events trigger reconciliation; they are hints, not a complete record. Rescan paths after event bursts, application restart, watcher overflow, or reconnect.

The server exposes ETags on DAV responses and updates ancestor ETags when content changes. It supports conditional writes. It does not support infinite-depth listing. No sync-token or sync-collection support was found; hourly checks must enumerate selected trees. GoFileServer gives all folders above a change new ETags for changes made through the server, also through mounts and shares, so a run after a local change reuses the stored list of each folder whose ETag is unchanged, and never removes a local file or folder because of such a list. A file changed directly on the server's disk is seen only when its own folder is listed, so the runs at start, every hour and on request list everything.

## Reconciliation behavior

Compare local state and remote state with the last successful baseline:

- Changed locally only: upload, conditional on the baseline remote ETag.
- Changed remotely only: download to a temporary file, verify transfer completion, then atomically replace the local file.
- Changed on both sides: compare the contents first; equal files are not a conflict. Otherwise preserve local data, do not overwrite remote data, and surface a conflict requiring user action.
- New local file: upload unless excluded.
- New remote file: download unless excluded.
- Local deletion: issue remote `DELETE` only when the baseline confirms the remote item is still the same version. If remote changed independently, report conflict and preserve remote data.
- Remote deletion: move unchanged local copy to OS trash. If local content changed since baseline, leave it in place and report conflict. If the content came from a file whose old name this run deletes on the server, it is the last copy: upload it as new.
- Names that differ only in upper and lower case, or in the Unicode form of a letter: a disk that ignores this has one place for them. It belongs to the name with a sync history, else to the first one on the server; the other name is listed. The disk decides, not the operating system. A local rename that changes only the case stays local.
- Order: deletions on the server come last, after all uploads, because a renamed file looks like a deletion plus a new file. A deletion waits while a local file that may be the same one could not be uploaded.
- Deleted folder: remove it on the other side only when it is empty there. Each complete run records the folders that both sides have. Without that record, a folder on one side is a new one.
- Path that cannot be synced (symbolic link, unreadable file, refusal by the server, name the system does not allow): list it with its cause, leave it and everything below it alone, and go on. Only a lost connection, a refused login, a full disk or Stop ends a run.
- Excluded path: do not download or upload its contents. Persist exclusions and never interpret excluded remote files as local deletions.
- Offline: retain queued intent and baseline; retry safely after connectivity returns. Reconcile current state before replaying destructive operations.

For conflicting files, retain the original local pathname and do not download over it. Report the remote ETag and local state in the conflict view. The conflict stays visible and blocks automatic action on that path until the user keeps the local version, the server's version (the local one goes to the OS trash), or both.

## User experience

The UI provides server/account setup, app-password entry, sync mapping creation, remote folder picker, local folder picker, selective file/folder exclusions, and per-mapping pause/resume. A status view shows syncing, idle, offline, and error states. An activity view shows recent transfers and conflicts with a **Sync now** action. A search view asks every account for files and folders by name. Each account shows its own results or error. A result links to the server's web page and, if a sync folder has a copy, shows it in the file manager. It never opens the file itself.

Support multiple mappings, including mappings across different servers and accounts. Validate that local mappings do not overlap in ways that create ambiguous ownership; reject nested local destinations across mappings in v1. Reject a local destination inside the client's own application-data directory.

## Persistence and security

Store accounts and mapping registry in shared local SQLite under app data. Store each mapping's sync baselines, exclusions, conflicts, and pending operations in its own SQLite file under a mappings subdirectory. Migrate existing per-mapping rows from the shared database without losing interrupted sync state.

Keep credentials separate from all SQLite databases. Use MyGo's native credential store integration when available. If unavailable, use an owner-only plaintext file under the user config directory.

Support HTTP and HTTPS. HTTP exposes credentials and file contents without encryption; validate TLS for HTTPS. Redact credentials and authorization headers from logs. Expose only typed app services to the UI; do not expose arbitrary filesystem or shell access.

## Reliability and performance

Use bounded parallel transfers and stream file contents rather than buffering entire files in memory. Write downloads to a temporary sibling file and rename only after successful completion. Use conditional operations to avoid races. Retry transient network and server errors with bounded exponential backoff; do not retry permanent authorization or validation failures without user action.

Use native filesystem notifications through a cross-platform Go watcher, with debouncing and periodic local reconciliation to recover missed events. Network filesystems and platform watcher limits may require polling fallback. Surface watcher errors and keep server polling available even when local watching fails.

For large files, begin with standard WebDAV `GET` and `PUT`. Add resumable/chunked upload only after confirming GoFileServer's chunked upload v2 contract and demonstrating the need. Do not invent a separate protocol in the client.

## Testing and acceptance

- Unit-test reconciliation for local-only, remote-only, simultaneous edits, both deletion directions, exclusions, and stale ETags.
- Integration-test against GoFileServer WebDAV for per-directory `PROPFIND`, `GET`, `PUT`, `MKCOL`, `DELETE`, and conditional requests.
- Test offline queue recovery after restart and reconnect, including state changes made while offline.
- Test watcher event coalescing, atomic-save editor patterns, watcher overflow, and polling fallback.
- Test OS-trash behavior on Windows, macOS, and Linux; if platform trash is unavailable, preserve the file and show an actionable error.
- Test two accounts on one server and accounts on distinct servers, with independent mappings and credentials.
- Test large files, interrupted transfers, server-side changes during upload/download, path encoding, Unicode names, and permission errors.
- Build and manually verify packaged UI on Windows, macOS, and Linux.

Acceptance: a user can configure multiple accounts and mappings, select exclusions, sync local and remote changes both ways, recover queued changes after reconnect, and see conflicts without silent data loss.

## Risks and open verification

- Verify exact GoFileServer `DELETE` semantics and that ordinary DAV deletion moves files to server trash in all supported storage configurations.
- Verify ETag and ancestor ETag behavior of S3-backed files changed outside the server (changes through the server, also via mounts, are verified).
- Verify application-password revocation and whether the client should expose a revoke action.
- Verify MyGo credential-vault availability and select a cross-platform OS-trash integration during implementation.
- Define user resolution actions for persistent conflicts after v1 behavior is implemented.
- Select packaging and update mechanism during project setup; current decision is MyGo with a Go engine.

## References

- GoFileServer implementation and design: `../goFileServer/internal/dav/`, `../goFileServer/docs/DESIGN.md`.
- Nextcloud conflict behavior: https://docs.nextcloud.com/server/stable/user_manual/en/desktop/conflicts.html
- Nextcloud desktop selective sync: https://docs.nextcloud.com/server/stable/user_manual/en/desktop/syncing.html
- MyGo framework source and architecture: ../mygo/docs/architecture.md

## Overview

**Creative North Star: “The Quiet File Desk.”** The interface is a calm, low-noise place to connect accounts, choose folders, and check sync state. Account setup and folder mapping stay distinct; activity and conflicts remain easy to find.

Graphite surfaces carry routine work. Mint marks primary actions, while warm coral calls attention to conflicts. Panels use tonal separation, fine borders, a subtle shadow, and rounded controls. The current UI has no additional brand assets or visual references.

**Key Characteristics:**
- Calm and operational rather than promotional.
- Mint identifies the main action; warm coral identifies conflict state.
- Server, remote folder, and local folder remain explicit in the setup flow.

## Colors

The palette pairs graphite workspace surfaces with mint actions and a warm conflict signal.

### Primary
- **Mint Action** (#92d8bd): Primary buttons and focus borders.
- **Deep Green Ink** (#10251e): Text on mint primary buttons.
- **Conflict Coral** (#f0b5a5): Conflict paths and conflict messages.

### Neutral
- **Graphite Background** (#0b1017): App canvas.
- **Soft White** (#e8edf5): Primary text on dark surfaces.
- **Muted Blue Gray** (#91a0b3): Supporting text.
- **Slate Border** (#253142): Section outlines.
- Field surfaces use #0c131d; secondary buttons use #263444; placeholder text uses #8b99aa. Panels use a subtle dark gradient from rgba(20,30,43,.96) to rgba(15,23,33,.96).

### Kalium palette
Users can select the Kalium palette in Settings > Appearance. Mint stays the default. Kalium follows the light, dark or system theme.
- **Dark:** Ink (#17122b) canvas, mist (#efe4fc) text, lilac (#c9a4f4) actions and focus.
- **Light:** Mist (#efe4fc) canvas, ink (#17122b) text, cobalt (#2233a6) actions and focus.
- Conflict and danger colors do not change with the palette.

## Typography

**Display / Body / Label Fonts:** System sans via `ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif`; status uses `ui-monospace, SFMono-Regular, Consolas, monospace`. The system stack keeps the native desktop reading feel without shipping a font asset.

### Hierarchy
- **Display** (400, clamp(34px, 6vw, 52px), 1.04 line height, -.045em tracking): Main app heading.
- **Title** (400, 17px, -.015em tracking): Section headings.
- **Body** (400, 16px): Introductory copy.
- **Supporting text** (400, 13px): Section descriptions.
- **Label** (600, 12px): Form labels; inputs and buttons use 13px text.
- **Status** (400, 12px, 1.6 line height): Sync feedback in monospace.

## Layout

The desktop content column is capped at 820px. It uses 28px horizontal page gutters, 24px panel insets, and 14px vertical section gaps. Forms use two columns above 600px and one column at or below 600px. At mobile width, page gutters are 16px and panel insets are 19px. Mapping rows use two columns on wider screens and one column below 600px.

## Elevation & Depth

Sections combine a thin border and a low-contrast shadow over the dark canvas. The shadow is `0 16px 38px #00000018`; panel fill is the gradient documented in Colors. Inputs and mapping rows use a darker inset surface without shadow.

**Shadow Vocabulary:** `0 16px 38px #00000018` for section panels only.

## Shapes

Controls and mapping rows use an 8px radius. Sections use a 14px radius. Borders are 1px and low contrast; avoid pill shapes for large controls.

## Components

**Primary Buttons.** Mint fill, dark text, 40px height, 16px horizontal padding, and 8px radius. Hover slightly brightens and lifts the button; disabled controls reduce opacity. Keyboard focus uses the browser's visible focus treatment.

**Secondary Buttons.** Slate fill (#263444) with soft white text. Use for supporting actions such as folder browsing.

**Inputs and Selects.** Dark field fill (#0c131d), 42px height, 12px horizontal padding, and 8px radius. Placeholder text uses #8b99aa. Focus changes the border to mint and adds a restrained 3px translucent ring.

**Sections.** Group one setup or status task in each 14px-radius tonal panel. Use a fine border and the single panel shadow; keep headings and supporting copy above the section's controls.

**Mapping Rows.** Show remote URL and local path as separate text fields inside a dark, bordered row. Let long paths wrap rather than clip.

**Status and Conflicts.** Sync state uses a live status region and mint text. Conflict paths use warm coral and remain listed until resolved or reconciled.

## Do's and Don'ts

### Do:
- **Do** use mint for the main action and warm coral for conflicts.
- **Do** keep server account setup, folder mapping, sync activity, and conflicts easy to distinguish.
- **Do** let long local and remote paths wrap within their rows.

### Don't:
- **Don't** use the conflict color for routine actions.
- **Don't** hide sync errors or conflicts inside decorative status indicators.
- **Don't** replace the system font stack with a bundled display face without a confirmed brand requirement.
