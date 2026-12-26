bin=$prefix/bin/kaliumdrive
doc=$prefix/share/doc/kaliumdrive
desktop=$prefix/share/applications/kaliumdrive.desktop
icon=$prefix/share/icons/hicolor/512x512/apps/kaliumdrive.png
if [ "${1-}" = --uninstall ]; then
    [ -f "$doc/shell-install" ] || { echo "No shell installation at $prefix" >&2; exit 1; }
    rm -f -- "$bin" "$desktop" "$icon" "$doc/LICENSE" "$doc/THIRD_PARTY_LICENSES.txt" "$doc/shell-install"
    echo "Removed KaliumDrive. Settings and synced files are unchanged."
    exit 0
fi
if [ -e "$bin" ] && [ ! -f "$doc/shell-install" ]; then
    echo "$bin already exists. Move it aside first." >&2
    exit 1
fi
mkdir -p "$prefix/bin"
stage=$(mktemp -d "$prefix/bin/.kaliumdrive.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
trap 'exit 1' HUP INT TERM
line=$(awk '/^# PAYLOAD$/ { print NR+1; exit }' "$0")
tail -n "+${line:?}" "$0" > "$stage/payload"
printf '%s  %s\n' '@DIGEST@' "$stage/payload" | sha256sum -c - >/dev/null
tar xf "$stage/payload" -C "$stage" "kaliumdrive-linux-$arch.tar.gz"
tar xzf "$stage/kaliumdrive-linux-$arch.tar.gz" -C "$stage" --strip-components=1
for f in kaliumdrive icon.png kaliumdrive.desktop LICENSE THIRD_PARTY_LICENSES.txt; do
    test -s "$stage/$f"
done
# Quote the absolute path even if ~/.local/bin is outside the desktop's PATH.
escaped=$(printf '%s' "$bin" | sed 's/[%]/%%/g; s/[\\"$`]/\\\\&/g')
printf 'Exec="%s"\n' "$escaped" >> "$stage/entry"
sed '/^Exec=/d' "$stage/kaliumdrive.desktop" >> "$stage/desktop"
cat "$stage/entry" >> "$stage/desktop"
install -Dm644 "$stage/desktop" "$desktop"
install -Dm644 "$stage/icon.png" "$icon"
for f in LICENSE THIRD_PARTY_LICENSES.txt; do install -Dm644 "$stage/$f" "$doc/$f"; done
touch "$doc/shell-install"
chmod 755 "$stage/kaliumdrive"
mv -fT "$stage/kaliumdrive" "$bin"
echo "Installed KaliumDrive at $bin"
exit 0
# PAYLOAD
