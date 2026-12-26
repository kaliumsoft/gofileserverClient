#!/bin/sh
set -eu
prefix=/usr/local
if [ "${1-}" = --user ]; then prefix=${HOME:?}/.local; shift; fi
case "$#:${1-}" in
    0:|1:--uninstall) ;;
    *) echo "Usage: sh $0 [--user] [--uninstall]" >&2; exit 1 ;;
esac
[ "$(uname -s)-$(uname -m)" = "Linux-@MACHINE@" ] || { echo "Requires Linux @MACHINE@" >&2; exit 1; }
