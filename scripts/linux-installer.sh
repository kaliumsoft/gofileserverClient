#!/usr/bin/env bash
# Build the Linux shell installer for both processor types. Run after scripts/package.sh linux amd64 and arm64.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
tar -cf "$tmp/payload.tar" -C dist kaliumdrive-linux-amd64.tar.gz kaliumdrive-linux-arm64.tar.gz
digest=$(sha256sum "$tmp/payload.tar" | cut -d' ' -f1)
out=dist/kaliumdrive-linux-install.sh
cat packaging/{install-linux,check-running,install-payload}.sh | sed "s/@DIGEST@/$digest/" > "$out"
cat "$tmp/payload.tar" >> "$out"
chmod +x "$out"
