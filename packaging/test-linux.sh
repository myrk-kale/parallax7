#!/usr/bin/env bash
set -euo pipefail
dist=$(cd "$1" && pwd)
test_install() {
  docker run --rm -v "$dist:/packages:ro" -w /packages "$1" sh -ec "$2
    /usr/bin/parallax7 server logs --help 2>&1 | grep -q watch"
}
test_install ubuntu:24.04 'apt-get install -y ./parallax7-*-linux-amd64.deb'
test_install fedora:latest 'dnf --disablerepo="*" install -y ./parallax7-*-linux-amd64.rpm'
test_install opensuse/tumbleweed:latest 'zypper --non-interactive --no-refresh --no-gpg-checks install ./parallax7-*-linux-amd64.rpm'
test_install archlinux:base 'pacman -U --noconfirm ./parallax7-*-linux-amd64.pkg.tar.zst'
test_install alpine:latest 'apk add --no-network --allow-untrusted ./parallax7-*-linux-amd64.apk'
