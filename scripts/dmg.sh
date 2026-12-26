#!/usr/bin/env bash
set -euo pipefail
stage=$1
app="$stage/KaliumDrive.app"
exe="$app/Contents/MacOS/KaliumDrive"
lipo -verify_arch x86_64 arm64 "$exe"
otool -arch all -l "$exe" | awk '/minos/ { seen++; if ($2+0 > 13) exit 1 } END { if (!seen) exit 1 }'
if [[ -n ${APPLE_P12:-} ]]; then
  tmp=$(mktemp -d)
  keychain="$tmp/signing.keychain-db"
  trap 'security delete-keychain "$keychain"; rm -rf "$tmp"' EXIT
  password=$(openssl rand -hex 24)
  security create-keychain -p "$password" "$keychain"
  security unlock-keychain -p "$password" "$keychain"
  printf '%s' "$APPLE_P12" | base64 -D > "$tmp/cert.p12"
  security import "$tmp/cert.p12" -k "$keychain" -P "$APPLE_PASSWORD" -T /usr/bin/codesign
  security set-key-partition-list -S apple-tool:,apple: -s -k "$password" "$keychain" >/dev/null
  security list-keychains -d user -s "$keychain" "$HOME/Library/Keychains/login.keychain-db"
  sign() { codesign --force --timestamp --options runtime --sign "$APPLE_IDENTITY" "$1"; }
  sign "$app"
fi
codesign --verify --deep --strict "$app"
"$exe" help
ln -s /Applications "$stage/Applications"
hdiutil create -ov -format UDZO -volname KaliumDrive -srcfolder "$stage" "$stage.dmg"
if [[ -n ${APPLE_P12:-} ]]; then
  sign "$stage.dmg"
  xcrun notarytool submit "$stage.dmg" --apple-id "$APPLE_ID" --team-id "$APPLE_TEAM" --password "$APPLE_APP_PASSWORD" --wait
  xcrun stapler staple "$stage.dmg"
  xcrun stapler validate "$stage.dmg"
fi
hdiutil verify "$stage.dmg"
