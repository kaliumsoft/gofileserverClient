# Product

<!-- impeccable:product-schema 1 -->

## Platform

adaptive

## Users

GoFileServer users who want selected server folders kept in sync with folders on their local devices.

## Product Purpose

GoFileServer Sync lets users access and maintain selected files across their GoFileServer account and local folders. Success means users can keep those copies in sync across devices and recover from conflicts or offline periods without silent data loss.

## Positioning

The client uses GoFileServer's existing WebDAV interface. It needs no new server API. Its sync behavior preserves both versions when changes conflict and reports the conflict instead of silently overwriting data.

## Operating Context

Users configure multiple server accounts and map remote folders to local folders. They may use different servers and accounts on the same device. The client supports manual sync and is intended to reconcile changes during normal use, after reconnect, and after restart.

## Capabilities and Constraints

- The intended product supports two-way file sync, exclusions, continuous local watching, hourly server checks, manual sync, offline recovery, and visible conflict reporting.
- Local deletions propagate through WebDAV `DELETE`. Unchanged local files affected by remote deletion go to the operating system trash; locally changed files remain and are reported.
- Conflicting edits preserve the local copy and leave the remote version on the server until the user resolves the conflict.
- The current implementation is an early MVP: account and mapping setup, manual two-way file sync, conditional WebDAV transfers, and conflict records. Background watching, hourly checks, offline queues, exclusions, and trash integration are not implemented yet.
- The current desktop app targets Windows, macOS, and Linux. Future Android and iOS apps are a product direction; do not treat them as currently supported.
- Android and iOS should be considered when shaping shared sync behavior and data contracts, while allowing each platform to use its appropriate interface and filesystem access.
- Use only existing WebDAV endpoints. Do not require gRPC or new server APIs. WebDAV listings must walk one directory at a time because the server rejects `Depth: infinity`.
- Support HTTP and HTTPS, validate TLS for HTTPS, and warn that HTTP exposes credentials and file contents. Prefer the operating system credential vault; when unavailable, store passwords in owner-only plaintext files under the user config directory.
- Keep accounts and mapping registry in shared app-data SQLite. Store each mapping's baselines, exclusions, conflicts, and pending state in its own SQLite file. Reject overlapping local mappings and destinations inside app data.
- The CLI and desktop app share the same engine, registry, per-mapping databases, and credential references. The CLI must not accept passwords as command-line arguments.

## Brand Commitments

The current app name is GoFileServer Sync. No additional brand assets or voice rules are established.

## Evidence on Hand

- `DESIGN.md` records the intended sync behavior, WebDAV contract, security requirements, reliability goals, and acceptance criteria.
- `README.md` describes current MVP behavior and setup requirements.
- `main.go`, `store.go`, and `sync.go` are the current Go/MyGo implementation.
- No user research, testimonials, product imagery, or accessibility standard is recorded. Do not invent these.

## Product Principles

- Preserve user data when sync state is ambiguous.
- Use the server's existing WebDAV contract; do not add server-specific APIs.
- Keep credentials separate from sync metadata and require protected storage.
- Reconcile observed state after missed events, restarts, and reconnects before replaying destructive work.
