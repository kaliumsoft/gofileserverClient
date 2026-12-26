#!/usr/bin/env bash
# Build one target in dist/. Usage: scripts/package.sh linux|windows|macos [amd64|arm64]
set -euo pipefail
cd "$(dirname "$0")/.."
arch=${2:-amd64}
case "$1/$arch" in linux/amd64|linux/arm64|windows/amd64|macos/amd64) ;; *) exit 1;; esac
if [[ $1 == macos ]]; then arch=universal; fi
name=kaliumdrive-$1-$arch

rm -rf "dist/$name"
mkdir -p "dist/$name"
# Shown at the bottom of the window.
version=$(git describe --tags --always)
if [[ $version != v* ]]; then version=0.0.0-dev.$version; fi
info="-X kaliumdrive/client.version=$version -X kaliumdrive/client.commit=$(git rev-parse HEAD) -X kaliumdrive/client.buildDate=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
# The MyGo CLI at the version of go.mod. GOOS must not be set here, or go run builds the CLI itself for it.
mygo_build() {
  local mygo=github.com/egoist/mygo
  go run "$mygo/cmd/mygo@$(go list -m -f '{{.Version}}' $mygo)" build -version "$version" "$@"
}
if [[ $1 == macos ]]; then
  # The MyGo CLI makes one app for both processor types and signs it. That needs a Mac, so codesign stops the script elsewhere.
  MACOSX_DEPLOYMENT_TARGET=13.0 MYGO_LDFLAGS=$info mygo_build -platform darwin/universal -skip-dmg -o "dist/$name"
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
  for bin in kaliumdrive kaliumdrive-cli; do
    rm -rf "$config"
    mkdir "$config"
    printf '{"name": "%s", "identifier": "%s", "publisher": "Kalium Software", "main": "kaliumdrive", "icon": "../../scripts/icon.png"}\n' \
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
  go build -trimpath -ldflags="-s -w $info" -o "dist/$name/kaliumdrive" .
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

case "$1" in
  linux)
    cp scripts/icon.png packaging/kaliumdrive.desktop "dist/$name/"
    cp "dist/$name/kaliumdrive" "dist/$name.bin"
    tar -C dist -czf "dist/$name.tar.gz" "$name"
    case "$arch" in amd64) machine=x86_64;; arm64) machine=aarch64;; *) exit 1;; esac
    digest=$(sha256sum "dist/$name.tar.gz" | cut -d' ' -f1)
    cat packaging/{install-linux,check-running,install-payload}.sh |
      sed -e "s/@MACHINE@/$machine/g" -e "s/@DIGEST@/$digest/" > "dist/$name-install.sh"
    cat "dist/$name.tar.gz" >> "dist/$name-install.sh"
    chmod +x "dist/$name-install.sh"
    sed "s|@STAGE@|dist/$name|g" packaging/nfpm.yml > "dist/$name/nfpm.yml"
    for format in deb rpm; do
      echo "$format" > "dist/$name/format"
      ARCH=$arch VERSION=${version#v} nfpm package -f "dist/$name/nfpm.yml" -p "$format" -t "dist/$name.$format"
    done
    ;;
  windows)
    (cd dist && python3 -m zipfile -c "$name.zip" "$name")
    ;;
  macos)
    scripts/dmg.sh "dist/$name"
    ;;
esac
rm -r "dist/$name"
