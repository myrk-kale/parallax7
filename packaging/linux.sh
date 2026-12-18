#!/usr/bin/env bash
set -euo pipefail
tag=${1:?expected release tag}
dist=${2:?expected directory containing release ZIPs}
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || exit 2
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
dist=$(cd "$dist" && pwd)
cp LICENSE "$work/"
config="$PWD/packaging/nfpm.yaml"
cd "$work"
for ARCH in amd64 arm64; do
  unzip -p "$dist/parallax7-$tag-linux-$ARCH.zip" parallax7 > parallax7
  chmod 755 parallax7
  go version -m parallax7 | grep -q "GOARCH=$ARCH"
  sed "s/^arch: ARCH/arch: $ARCH/;s/^version: VERSION/version: ${tag#v}/" "$config" > nfpm.yaml
  for format in deb rpm archlinux apk; do
    suffix=$format
    if [[ $format == archlinux ]]; then suffix=pkg.tar.zst; fi
    nfpm package -p "$format" -t "$dist/parallax7-$tag-linux-$ARCH.$suffix"
  done
done
