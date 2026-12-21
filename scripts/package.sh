#!/usr/bin/env bash
# Build one release archive in dist/. Usage: scripts/package.sh linux|windows
set -euo pipefail
cd "$(dirname "$0")/.."
export GOOS=$1 GOARCH=amd64 CGO_ENABLED=0
name=gofileserver-sync-$GOOS-$GOARCH
bin=gofileserver-sync
ldflags="-s -w"
if [[ $GOOS == windows ]]; then bin+=.exe; ldflags+=" -H windowsgui"; fi

rm -rf "dist/$name"
mkdir -p "dist/$name"
go build -trimpath -ldflags="$ldflags" -o "dist/$name/$bin" .
cp LICENSE README.md "dist/$name/"

# The licenses of the linked modules require their notices to ship with the binary.
{
  echo "=== Go standard library"
  cat "$(go env GOROOT)/LICENSE"
  go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' . | sort -u |
    while read -r path version dir; do
      printf '\n=== %s %s\n' "$path" "$version"
      find "$dir" -maxdepth 1 -type f \( -iname 'LICENSE*' -o -iname 'COPYING*' -o -iname 'NOTICE*' \) -print0 | sort -z | xargs -0r cat | grep . ||
        { echo "no license file in $path" >&2; exit 1; }
    done
} > "dist/$name/THIRD_PARTY_LICENSES.txt"

cd dist
if [[ $GOOS == windows ]]; then
  rm -f "$name.zip"
  python3 -m zipfile -c "$name.zip" "$name"
else
  tar czf "$name.tar.gz" "$name"
fi
rm -r "$name"
