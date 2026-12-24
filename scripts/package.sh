#!/usr/bin/env bash
# Build one release archive in dist/. Usage: scripts/package.sh linux|windows|macos
set -euo pipefail
cd "$(dirname "$0")/.."
arch=amd64
if [[ $1 == macos ]]; then arch=universal; fi
name=gofileserver-sync-$1-$arch

rm -rf "dist/$name"
mkdir -p "dist/$name"
if [[ $1 == macos ]]; then
  # The MyGo CLI makes one app for both processor types and signs it. That needs a Mac, so codesign stops the script elsewhere.
  mygo=github.com/egoist/mygo
  go run "$mygo/cmd/mygo@$(go list -m -f '{{.Version}}' $mygo)" build -platform darwin/universal -skip-dmg \
    -version "$(git describe --tags --always)" -o "dist/$name"
  mv "dist/$name"/darwin-universal/*.app "dist/$name/"
  rmdir "dist/$name/darwin-universal"
  codesign --verify --deep --strict "dist/$name"/*.app
  export GOOS=darwin COPYFILE_DISABLE=1 # tar would add a ._ file for every extended attribute
else
  export GOOS=$1 GOARCH=$arch CGO_ENABLED=0
  bin=gofileserver-sync
  ldflags="-s -w"
  if [[ $GOOS == windows ]]; then
    # A program built with windowsgui gets no terminal, so commands need a second one without it.
    go build -trimpath -ldflags="$ldflags" -o "dist/$name/$bin-cli.exe" .
    bin+=.exe; ldflags+=" -H windowsgui"
  fi
  go build -trimpath -ldflags="$ldflags" -o "dist/$name/$bin" .
fi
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
