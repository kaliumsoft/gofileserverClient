#!/usr/bin/env bash
set -euo pipefail
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp/Drive user" XDG_CONFIG_HOME="$tmp/config"
installer=dist/kaliumdrive-linux-install.sh
bin="$HOME/.local/bin/kaliumdrive"
mkdir -p "$XDG_CONFIG_HOME/gofileserver-sync/mappings"
echo history > "$XDG_CONFIG_HOME/gofileserver-sync/mappings/fixture"
for pass in 1 2; do
  sh "$installer" --user
  "$bin" help >/dev/null
  cmp "$bin" dist/kaliumdrive-linux-amd64.bin
  grep -F "Exec=\"$bin\"" "$HOME/.local/share/applications/kaliumdrive.desktop"
done
cp "$installer" "$tmp/bad.sh"
echo extra >> "$tmp/bad.sh"
if sh "$tmp/bad.sh" --user; then exit 1; fi
mkdir "$tmp/fake"
cat > "$tmp/fake/uname" <<'END'
#!/bin/sh
case "$1" in -s) echo Linux ;; -m) echo "$FAKE_MACHINE" ;; *) exit 1 ;; esac
END
chmod +x "$tmp/fake/uname"
if FAKE_MACHINE=riscv64 PATH="$tmp/fake:$PATH" sh "$installer" --user; then exit 1; fi
HOME="$tmp/arm user" FAKE_MACHINE=aarch64 PATH="$tmp/fake:$PATH" sh "$installer" --user
cmp "$tmp/arm user/.local/bin/kaliumdrive" dist/kaliumdrive-linux-arm64.bin
"$bin" help >/dev/null
sh "$installer" --user --uninstall
test ! -e "$bin"
grep -q history "$XDG_CONFIG_HOME/kaliumdrive/mappings/fixture"
for arch in arm64 amd64; do
  base=dist/kaliumdrive-linux-$arch
  test "$(dpkg-deb -f "$base.deb" Architecture)" = "$arch"
  test -s "$base.rpm"
  test -s "$base.bin"
done
