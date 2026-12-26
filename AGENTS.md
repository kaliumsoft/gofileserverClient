# Project website

Edit the public project website in [`site/kaliumdrive/` in `kaliumsoft/.github`](https://github.com/kaliumsoft/.github/tree/main/site/kaliumdrive). With sibling checkouts, use `../dot_github/site/kaliumdrive/`. The site is published at https://kaliumsoft.dev/kaliumdrive/.

# Packaging

- Ship Windows x64 setup and ZIP, Linux amd64 and arm64 DEB, RPM and tarball, plus one Linux shell installer for both. Build the universal macOS DMG on GitHub-hosted runners, on release tags only. No AppImage.
- Do not publish legacy archive names or executable aliases. Keep migration from GoFileServer Sync and never reuse the old GitHub repository name.

# Go conventions

## Checks before finishing

The `test` job in `.github/workflows/ci.yml` runs these:

- `test -z "$(gofmt -l .)" || { gofmt -l .; exit 1; }` (`gofmt -l .` must print nothing)
- `go vet ./...`
- `GOOS=windows go vet ./...`
- `go test -race -count=1 ./...`

Also run `go test -count=1 ./...`, without the race detector. CI runs it only on macOS (job `build`, with `-timeout 5m`).

## Package layout

- `main.go`: the only `package main`. It embeds `ui/` and calls `client.Run(web)`.
- `client/`: desktop app, command line and sync.
- `storage/`: opens SQLite databases and runs queries and transactions.
- `filelock/`: non-blocking file locks and disk-full detection, for Unix and Windows.
- `exclusions/`: matches paths against exclusion rules and embeds the Nextcloud list.

## State

- Keep shared state together with its lock in one struct, as `desktop` (with its `background` and `backoff` fields) and `signingIn` do. Prefer that over a new package-level variable.
- Test seams are package-level variables that tests replace: `davClient`, `openBrowser`, `loginPollInterval`, `loginFlowTTL`, `removeLockWait`, `cliRetryBase`, `trashItem`, `smallDownload`, `watchFiles`, `localRetryDelay`. Restore the old value when the test ends.
- `exclusions.Nextcloud` is read-only embedded data.

## Errors

- To add context to a returned error, say which operation failed and wrap with `%w`. A plain `return err` is common too.
- Outside tests, compare errors with `errors.Is` or `errors.As`. The exception is `err == io.EOF` or `err != io.EOF` on a direct read.
- Error text that users see says what they can do about it, where they can do something.

## Naming and receivers

- All methods of a type use the same receiver kind, pointer or value.
- `ui/main.js` calls `Service` methods by name (``mygo.call(`Service.${method}`)``) and reads JSON fields by name. The methods are spread over several files in `client/`. Do not rename a method or a JSON field without changing the UI.

## Compatibility

Nextcloud and ownCloud client/server compatibility is a must. This client works with Nextcloud, ownCloud and older goFileServer versions. A feature that only goFileServer has is optional: without it, the client does the same over WebDAV.

Do not change these without a migration decision:

- CLI commands, flags and help text.
- The data folder (`--config DIR`, by default `kaliumdrive` in `os.UserConfigDir()`) and its files `settings.db` and `mappings/<id>.sqlite3`.
- The SQLite schema, the SQL text in `client/`, and the keys stored in the `state` and `registry_state` tables.
