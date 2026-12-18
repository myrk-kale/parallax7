#!/bin/sh
# Download and verify as the current user. Elevate only the native installer.
set -eu
tag=${PARALLAX7_VERSION:-v0.4.0}
case "$tag" in
  v[0-9]*) ;;
  *) echo "Expected a vX.Y.Z release tag" >&2; exit 2 ;;
esac
case "$tag" in *[!v0-9.]*) exit 2 ;; esac
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "Supported architectures: x86_64, aarch64" >&2; exit 1 ;;
esac
manager=${1:-}
case "$manager" in
  apt) ext=deb ;;
  dnf|zypper) ext=rpm ;;
  pacman) ext=pkg.tar.zst ;;
  apk) ext=apk ;;
  *) echo "Usage: sh install.sh apt|dnf|zypper|pacman|apk" >&2; exit 2 ;;
esac
command -v "$manager" >/dev/null || { echo "$manager is unavailable" >&2; exit 1; }
base="https://github.com/myrk-kale/parallax7/releases/download/$tag"
file="parallax7-$tag-linux-$arch.$ext"
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cd "$dir"
download() {
  if command -v curl >/dev/null; then
    curl -fsSL "$base/$1" -o "$1"
  else
    wget -q -O "$1" "$base/$1"
  fi
}
if [ "$tag" = v0.4.0 ]; then sums=SHA256SUMS-linux; else sums=SHA256SUMS; fi
download "$sums"
download "$file"
awk -v file="$file" '$2 == file {print; count++} END {exit count != 1}' "$sums" > selected.sum
sha256sum -c selected.sum
run() {
  if [ "$(id -u)" = 0 ]; then "$@"; else sudo "$@"; fi
}
case "$manager" in
  apt|dnf) run "$manager" install "./$file" ;;
  zypper) run zypper install "./$file" ;;
  pacman) run pacman -U "./$file" ;;
  apk) run apk add --allow-untrusted "./$file" ;;
esac
