# KaliumDrive

[Website](https://kaliumsoft.dev/kaliumdrive/) · [Downloads](https://github.com/kaliumsoft/KaliumDrive/releases/latest)

Desktop and CLI client for [GoFileServer](https://github.com/kaliumsoft/goFileServer).
It also works with [Nextcloud](https://nextcloud.com/) and
[ownCloud](https://owncloud.com/) servers. It is built in Go with
[MyGo](https://github.com/egoist/mygo). The UI uses MyGo's
system webview. Account passwords use MyGo's OS credential vault and never
enter the SQLite database. When no OS credential vault is available, passwords
are stored as plaintext files under the user's config directory with owner-only
permissions (`~/.config/kaliumdrive/credentials` on Linux).

## Install

Quit GoFileServer Sync first. The first launch moves its default configuration
to `kaliumdrive` if the destination is missing or empty. Custom `--config`
paths stay in place. Accounts, folder history and passwords carry over.
Remove old portable binaries yourself and update scripts to the new command.
On macOS, remove any old development build from Login Items.

- Windows x64 — run setup for your account or choose all users. A portable ZIP includes both the app and CLI.
- macOS 13 or later — open the universal DMG and drag KaliumDrive to Applications.
- Linux amd64 and arm64 — choose the DEB, RPM or portable tarball for your processor, or the shell installer below, which works on both.

```sh
# For your account
sh kaliumdrive-linux-install.sh --user
# Or for all users
sudo sh kaliumdrive-linux-install.sh
```

Append `--uninstall` to the same command to remove the shell installation.
Turn off start at sign-in before uninstalling. Settings and synced files remain.

## Run

```sh
go run .
```

SQLite is compiled into the executable through `modernc.org/sqlite`.
No SQLite shared library or extraction step is needed.

```sh
CGO_ENABLED=0 go build -o kaliumdrive .
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="-H windowsgui" -o kaliumdrive.exe .
```

Linux needs GTK 4.14 or later and WebKitGTK 6.0 (`libwebkitgtk-6.0-4` on Debian
and Ubuntu). Windows uses WebView2. macOS needs version 13 or later.

For builds without an Apple Developer ID, macOS may block the first launch. Open it once and choose Done, not Move to Trash. Then choose Open Anyway
in System Settings under Privacy & Security. Allow access to the local network
if your server is in it. After an update, macOS asks again whether the app may
read its saved passwords. The command line is inside the app:

```sh
"/Applications/KaliumDrive.app/Contents/MacOS/KaliumDrive" help
```

For unsigned Windows builds, Microsoft Defender may report the programs
as `Trojan:Script/Wacatac.H!ml`. This is a guess of its machine-learning model,
and we consider it a false positive. You can compare your download with
`SHA256SUMS` in the release, or build the programs from source.

To build against a local MyGo checkout, run `go work init . ../mygo`. Do not
commit the `go.work` file.

## Release

CI builds Linux packages with nFPM v2.43.4 and compiles Windows setup with
Inno Setup 6. Only a `v*` tag publishes a release with SHA256SUMS and runs the
universal macOS build. A tag publishes immediately.

Optional signing secrets for Windows are `WINDOWS_PFX` (base64) and
`WINDOWS_PASSWORD`. For Apple signing and notarization set `APPLE_P12`
(base64), `APPLE_PASSWORD`, `APPLE_IDENTITY`, `APPLE_ID`, `APPLE_TEAM` and
`APPLE_APP_PASSWORD`. Without certificates the Windows files are unsigned
and macOS uses an ad hoc signature.

## Accounts and sync

To add an account, enter the server URL and choose **Sign in with browser**, then
approve in the browser. **Use an app password instead** asks for the user name and
an app password, as the CLI does.

An optional account alias shortens the displayed remote path to `Work:Documents`.
Edit only the alias with the password blank. CLI account commands accept
`--alias NAME` after the username.

The Search tab finds files and folders on your servers by name, also those that
are not on this device. It uses Nextcloud's search API
(`/ocs/v2.php/search/providers/files/search`). Sync works without it.

Release builds check GitHub for a newer stable release at startup. Choose
Later, Skip this version or Update. The About tab can check again even after
you skip. Downloads start only after approval and must match GitHub's SHA-256
digest and size. System-wide Linux updates require `pkexec`. Quit before
continuing in Windows setup, extracting a portable ZIP or replacing the Mac
app from the mounted DMG. Restart after installation.

About also shows the build details and each server's version. For servers
without goFileServer's version endpoint it uses `status.php`.

In the desktop queue, different servers run in parallel by default. Turn
this off in Sync settings to run one folder at a time. Running jobs finish
when the setting changes. Up and Down reorder waiting folders. Stop cancels
one run and Stop all clears the queue and cancels all current runs. Completed
changes stay in place. Pause a folder to prevent future automatic runs.
Within a folder, small files (up to 8 MiB) are downloaded four at a time,
larger ones one after another.

Listing progress uses the previous completed remote listing as an estimate.
The first scan shows files found. Counts exclude ignored files and folders.
After listing, the client knows the exact number of remote files to check.

**Start when you sign in** in Settings starts the app when you sign in. It is off
by default. If **Minimize and close to system tray** is on and a tray is there,
the app then starts in the tray without showing its window.

Use Edit in Settings to change a folder’s account or paths. Changes
preserve exclusions and pause the folder with fresh sync history. Review
both paths before resuming. No files are moved.

The CLI uses the same database and credentials. On Windows use
`kaliumdrive-cli.exe` for commands: `kaliumdrive.exe` has no
terminal, so it prints nothing and cannot ask for a password.

```sh
go run . accounts
go run . help
go run . mappings --json
go run . sync
go run . sync --mapping MAPPING_ID
go run . sync --verbose --progress
go run . add-account https://files.example.org alice
go run . edit-account ACCOUNT_ID https://files.example.org alice
go run . remove-account ACCOUNT_ID
go run . add-mapping ACCOUNT_ID REMOTE_PATH LOCAL_PATH
```

Use the ID from `mappings` to sync one active folder. Paused folders stay paused.
Adding or editing an account verifies the supplied password against the WebDAV root.
Changing server or username assigns new account and folder IDs, preserves exclusions,
and pauses folders with fresh sync history. Review paths before resuming.
Removal forgets the account, password and mappings. Local and remote files stay
in place. Old mapping databases remain on disk.

Accounts and folder settings live in `settings.db`. Each sync folder has a
separate database at `mappings/<mapping-id>.sqlite3` under MyGo's app data
directory, with its sync history, conflicts and exclusions.

`add-account` prompts for the app password without echo when run in a
terminal. It also reads the password from stdin when piped. HTTP is supported,
but sends credentials and files without encryption; use HTTPS on untrusted
networks. `add-mapping` takes a path relative to the selected account's user
folder, such as `Documents/Projects`; use `.` for that folder's root.
`sync --verbose` lists file actions; `sync --progress` reports remote scan
counts and per-file transfer bytes and percentages.

A path that cannot be synced, such as a symbolic link or a file that the server
refuses, does not stop the rest. `conflicts` lists it with its cause, and `sync`
then exits with an error status. Exclude such a path to leave it out for good.

Most Mac and Windows disks take `Foo.txt` and `foo.txt` for one file. If the
server has both, only one of them is synced there. A rename on such a disk that
changes only upper and lower case is not sent to the server.

The current app provides account and folder setup, two-way sync, conditional
WebDAV transfers, and visible conflict records. It preserves files on ambiguous
changes. Desktop builds add local folder watching, hourly reconciliation,
pause/resume, exclusions, offline recovery, and OS trash for remote deletions.
Mobile clients remain future work.

## Exclusion rules

Global exclusions start with the [Nextcloud desktop patterns](https://github.com/nextcloud/desktop/blob/master/sync-exclude.lst).
The Nextcloud cleanup marker `]` is stripped. Exclusions skip files on both sides.
They never request cleanup. Clear the global list and save to disable the defaults.

Each sync reads global rules first, then the folder’s rules. Last match wins.
Use one pattern per line. Names like `*.tmp` match at any depth. Patterns with
`/` start at the mapping root. Use `*` and `?` within a path component.
Paths accept both `/` and `\` separators. A directory rule covers its descendants. Prefix a rule with `!` to include a
match again. For example, exclude `reports` globally and add
`!reports/final.pdf` to one folder. Changes apply on the next sync.

## License

[AGPL-3.0](LICENSE)
