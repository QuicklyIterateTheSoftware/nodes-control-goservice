#!/bin/sh
# Makes this machine a node of the network of {{DOMAIN}}, or brings the agent of one up to date:
#
#   curl --proto '=https' -fsSL {{URL}}/join/sh | sudo sh
#
# It downloads the agent, checks it, and starts `nodes-agent join`, which asks for the join token here on
# the terminal, installs the systemd service and says at the end whether the node works.
# To undo it: sudo nodes-agent uninstall
#
# Everything is in main, called on the last line, so a download that is cut short runs nothing.
set -eu

die() {
  printf 'nodes: %s\n' "$*" >&2
  exit 1
}

main() {
  [ "$(id -u)" = 0 ] || die "this needs root: curl --proto '=https' -fsSL {{URL}}/join/sh | sudo sh"
  [ "$(uname -s)" = Linux ] || die 'the agent runs on Linux only.'
  case "$(uname -m)" in
    x86_64 | amd64) platform=linux-amd64 sum={{SHA256_AMD64}} ;;
    aarch64 | arm64) platform=linux-arm64 sum={{SHA256_ARM64}} ;;
    *) die "there is no agent for $(uname -m)." ;;
  esac
  ( : </dev/tty ) 2>/dev/null || die 'run it in a terminal: it asks for the join token.'

  mkdir -p /usr/local/bin
  file="$(mktemp /usr/local/bin/.nodes-agent.XXXXXX)"
  trap 'rm -f "$file"' EXIT
  trap 'exit 1' HUP INT TERM
  # curl tries again by itself after a failure in between, also when the service is busy (429).
  echo 'Downloading the agent {{VERSION}} ...'
  curl --proto '=https' -fsSL --connect-timeout 15 --speed-limit 1 --speed-time 30 --retry 5 "{{URL}}/join/nodes-agent/$platform" -o "$file" ||
    die 'the download failed. Nothing was changed.'
  printf '%s  %s\n' "$sum" "$file" | sha256sum -c - >/dev/null 2>&1 ||
    die 'the download is not the file that was released. Nothing was changed. Run the line again: a new release may have come in between.'
  chmod 0755 "$file"
  "$file" join --url '{{URL}}' --audience '{{AUDIENCE}}' </dev/tty
}

main "$@"
