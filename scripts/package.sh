#!/usr/bin/env bash
# Build one release archive in dist/. Usage: scripts/package.sh linux|windows|macos
set -euo pipefail
cd "$(dirname "$0")/.."
arch=amd64
if [[ $1 == macos ]]; then arch=universal; fi
name=gofileserver-sync-$1-$arch

rm -rf "dist/$name"
mkdir -p "dist/$name"
# Shown at the bottom of the window.
version=$(git describe --tags --always)
info="-X gofileserverclient/client.version=$version -X gofileserverclient/client.commit=$(git rev-parse HEAD) -X gofileserverclient/client.buildDate=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
# The MyGo CLI at the version of go.mod. GOOS must not be set here, or go run builds the CLI itself for it.
mygo_build() {
  local mygo=github.com/egoist/mygo
  go run "$mygo/cmd/mygo@$(go list -m -f '{{.Version}}' $mygo)" build -version "$version" "$@"
}
if [[ $1 == macos ]]; then
  # The MyGo CLI makes one app for both processor types and signs it. That needs a Mac, so codesign stops the script elsewhere.
  MYGO_LDFLAGS=$info mygo_build -platform darwin/universal -skip-dmg -o "dist/$name"
  mv "dist/$name"/darwin-universal/*.app "dist/$name/"
  rmdir "dist/$name/darwin-universal"
  codesign --verify --deep --strict "dist/$name"/*.app
  export GOOS=darwin COPYFILE_DISABLE=1 # tar would add a ._ file for every extended attribute
elif [[ $1 == windows ]]; then
  # Microsoft Defender reported programs without Windows resources as malware. The MyGo CLI adds an icon, version
  # information and a manifest. It takes the names from mygo.json, so each program gets its own: the name also
  # selects the folder of the web view's data, so it must be the name of the file.
  identifier=$(python3 -c 'import json; print(json.load(open("mygo.json"))["identifier"])')
  config=dist/$name.config # inside the module, so that mygo finds the package
  for bin in gofileserver-sync gofileserver-sync-cli; do
    rm -rf "$config"
    mkdir "$config"
    printf '{"name": "%s", "identifier": "%s", "publisher": "Kalium Software", "main": "gofileserverclient", "icon": "../../scripts/icon.png"}\n' \
      "$bin" "$identifier" > "$config/mygo.json"
    # mygo links with windowsgui, which gets no terminal, so commands need a program without it. The last -H wins.
    subsystem=
    if [[ $bin == *-cli ]]; then subsystem=-H=windows; fi
    CGO_ENABLED=0 MYGO_LDFLAGS="$info $subsystem" mygo_build -platform windows/amd64 -skip-installer -o "$PWD/$config/out" "$config"
    mv "$config/out/windows-amd64/$bin.exe" "dist/$name/"
  done
  rm -r "$config"
  export GOOS=windows GOARCH=$arch CGO_ENABLED=0
else
  export GOOS=$1 GOARCH=$arch CGO_ENABLED=0
  go build -trimpath -ldflags="-s -w $info" -o "dist/$name/gofileserver-sync" .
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
