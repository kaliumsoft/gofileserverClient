#!/bin/sh
set -eu
prefix=/usr/local
if [ "${1-}" = --user ]; then prefix=${HOME:?}/.local; shift; fi
case "$#:${1-}" in
    0:|1:--uninstall) ;;
    *) echo "Usage: sh $0 [--user] [--uninstall]" >&2; exit 1 ;;
esac
case "$(uname -s)-$(uname -m)" in
    Linux-x86_64) arch=amd64 ;;
    Linux-aarch64|Linux-arm64) arch=arm64 ;;
    *) echo "Requires Linux on x86_64 (amd64) or aarch64 (arm64)" >&2; exit 1 ;;
esac
