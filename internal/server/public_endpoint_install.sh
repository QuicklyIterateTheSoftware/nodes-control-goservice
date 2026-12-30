#!/bin/sh
# Installs standalone public-ingress on a public-endpoint machine during an open
# nodes-control invitation (nodes-156 / public-154 / qits-5995).
#
# Required environment variables (provided by the printed invitation one-liner):
#   QITS_PUBLIC_ENDPOINT_TOKEN  One-time enrollment secret (never passed on CLI)
#   QITS_PUBLIC_ENDPOINT_FILES  Base URL on nodes-control (e.g. https://nodes.public.<domain>/join)
# Optional environment variables:
#   QITS_PUBLIC_ENDPOINT_KEY    Download key header (Qits-Key) when fetched from outside
#
# Everything is in main, called on the last line, so a truncated download runs nothing.
set -eu

die() {
  printf 'public-endpoint: %s\n' "$*" >&2
  exit 1
}

fetch() {
  curl --proto '=https' -fsSL --connect-timeout 15 --speed-limit 1 --speed-time 30 --retry 5 "$@"
}

main() {
  [ "$(id -u)" = 0 ] || die 'this needs root: run the whole line again, with its "sudo". Nothing was changed.'
  [ "$(uname -s)" = Linux ] || die 'public-ingress runs on Linux only.'
  [ -n "${QITS_PUBLIC_ENDPOINT_TOKEN:-}" ] || die 'QITS_PUBLIC_ENDPOINT_TOKEN is required. Nothing was changed.'
  [ -n "${QITS_PUBLIC_ENDPOINT_FILES:-}" ] || die 'QITS_PUBLIC_ENDPOINT_FILES is required. Nothing was changed.'

  case "${QITS_PUBLIC_ENDPOINT_FILES}" in
    'https://'*) ;;
    *) die 'QITS_PUBLIC_ENDPOINT_FILES must be an https:// URL. Nothing was changed.' ;;
  esac

  version='{{VERSION}}'
  ca_sha256='{{MGMT_CA_SHA256}}'
  case "$(uname -m)" in
    x86_64 | amd64) platform=linux-amd64 sum='{{SHA256_AMD64}}' ;;
    aarch64 | arm64) platform=linux-arm64 sum='{{SHA256_ARM64}}' ;;
    *) die "unsupported architecture $(uname -m)." ;;
  esac

  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  trap 'exit 1' HUP INT TERM

  bin="$tmp/public-ingress"
  sig="$tmp/public-ingress.sig"
  ca_file="$tmp/mgmt-client-ca.pem"
  pub_file="$tmp/release-signing.pub"

  cat <<'QITS_MGMT_CA_EOF' > "$ca_file"
{{MGMT_CA_PEM}}
QITS_MGMT_CA_EOF

  cat <<'QITS_SIGNING_KEYS_EOF' > "$pub_file"
{{SIGNING_KEYS}}
QITS_SIGNING_KEYS_EOF

  url="${QITS_PUBLIC_ENDPOINT_FILES%/}/public-ingress/${version}/${platform}"
  key="${QITS_PUBLIC_ENDPOINT_KEY:-}"
  unset QITS_PUBLIC_ENDPOINT_KEY

  echo "Downloading public-ingress ${version} (${platform}) ..."
  if [ -n "$key" ]; then
    printf 'Qits-Key: %s\n' "$key" | fetch -H @- "$url" -o "$bin" ||
      die 'the binary download failed. Nothing was changed.'
    printf 'Qits-Key: %s\n' "$key" | fetch -H @- "${url}.sig" -o "$sig" ||
      die 'the signature download failed. Nothing was changed.'
  else
    fetch "$url" -o "$bin" ||
      die 'the binary download failed. Nothing was changed.'
    fetch "${url}.sig" -o "$sig" ||
      die 'the signature download failed. Nothing was changed.'
  fi

  printf '%s  %s\n' "$sum" "$bin" | sha256sum -c - >/dev/null 2>&1 ||
    die 'the downloaded binary does not match the pinned SHA-256. Nothing was changed.'

  chmod 0755 "$bin"
  exec "$bin" install \
    --mgmt-ca "$ca_file" \
    --ca-sha256 "$ca_sha256" \
    --signing-key-file "$pub_file" \
    --sig "$sig" \
    --version "$version"
}

main "$@"
