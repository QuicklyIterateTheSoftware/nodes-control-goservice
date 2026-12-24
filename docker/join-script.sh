#!/bin/sh
# Writes the script of a release, the public file nodes-join, from internal/server/join.sh:
#
#   docker/join-script.sh <version> <program for amd64> <program for arm64> > nodes-join
#
# The version and the two checksums go in, so the script fits the programs of its own release and vouches for them by
# itself. No address goes in: whoever runs the script names it in the environment.
set -eu
version="$1"
amd64="$(sha256sum "$2" | cut -d' ' -f1)"
arm64="$(sha256sum "$3" | cut -d' ' -f1)"
from="$(dirname "$0")/../internal/server/join.sh"

fail() {
  echo "join-script: $*" >&2
  exit 1
}

case "$version" in '' | *[!A-Za-z0-9._+-]*) fail "no version: $version" ;; esac
for part in VERSION SHA256_AMD64 SHA256_ARM64; do
  grep -q "{{$part}}" "$from" || fail "join.sh has no {{$part}}"
done
script="$(sed -e "s/{{VERSION}}/$version/g" -e "s/{{SHA256_AMD64}}/$amd64/g" -e "s/{{SHA256_ARM64}}/$arm64/g" \
  -e 's/{{URL}}//g' -e 's/{{AUDIENCE}}//g' -e 's/{{DOMAIN}}/this platform/g' "$from")"
case "$script" in *'{{'*) fail 'join.sh has a placeholder that a release cannot fill' ;; esac
printf '%s\n' "$script"
