#!/bin/sh
set -eu
for exe in /proc/[0-9]*/exe; do
    case "$(readlink "$exe" || true)" in
        */gofileserver-sync|*/kaliumdrive)
            echo "Quit KaliumDrive and GoFileServer Sync before continuing." >&2
            exit 1 ;;
    esac
done
