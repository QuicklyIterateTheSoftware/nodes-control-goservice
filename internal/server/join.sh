#!/bin/sh
# Makes this machine a node of the network of {{DOMAIN}}, or brings the agent of one up to date. The whole line, with
# the token, comes from `qits nodes invite --node <this machine>`:
#
#   (t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL {{URL}}/join/sh/<sha256> -o "$t" && printf '%s  %s\n' '<sha256>' "$t" | sha256sum -c - && sudo env QITS_NODES_TOKEN='<token>' sh "$t")
#
# or, for a machine outside, at the public host, which gives out the script and the agent only with the download key
# that is in the token:
#
#   (t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL -H 'Qits-Key: <key>' https://nodes.public.<domain>/join/sh/<sha256> -o "$t" && printf '%s  %s\n' '<sha256>' "$t" | sha256sum -c - && sudo env \
#     QITS_NODES_TOKEN='<token>' QITS_NODES_URL='...' QITS_NODES_AUDIENCE='...' QITS_NODES_FILES='https://nodes.public.<domain>/join' sh "$t")
#
# The public host is named with :8443 where the public ingress has that port, and without a port on 443.
#
# It downloads the agent, checks it, and starts `nodes-agent join`, which installs the systemd service, says at the end
# whether the node works and whether anything else on the machine changed. Without a token it asks for one here.
# To undo it: sudo nodes-agent uninstall
#
# THE TOKEN goes on in the environment only: never in a command line, never printed. Its download key, which lets nobody
# join, goes to curl on its input.
#
# It works as a plain file from another place too: the release fills in the version and the checksums, and the line
# sets, beside the token:
#   QITS_NODES_URL       the control service
#   QITS_NODES_AUDIENCE  whom the agent's tokens are for, when the URL does not say it
#   QITS_NODES_FILES     where the agent is: as nodes-agent/<version>/<platform> when it ends with /join (the public host of the
#                        control service), else as nodes-agent-<platform>/<version> (the public files of qits-artifacts)
#
# Everything is in main, called on the last line, so a download that is cut short runs nothing.
set -eu

die() {
  printf 'nodes: %s\n' "$*" >&2
  exit 1
}

# For every download. curl tries again by itself after a failure in between, also when the service is busy (429).
fetch() {
  curl --proto '=https' -fsSL --connect-timeout 15 --speed-limit 1 --speed-time 30 --retry 5 "$@"
}

main() {
  token="${QITS_NODES_TOKEN:-}"
  unset QITS_NODES_TOKEN # no other program needs it
  url="${QITS_NODES_URL:-}"
  audience="${QITS_NODES_AUDIENCE:-}"
  if [ -z "$url" ]; then
    url='{{URL}}'
    audience='{{AUDIENCE}}'
  fi
  version='{{VERSION}}'

  [ "$(id -u)" = 0 ] || die 'this needs root: run the whole line again, with its "sudo". Nothing was changed.'
  [ "$(uname -s)" = Linux ] || die 'the agent runs on Linux only.'
  case "$(uname -m)" in
    x86_64 | amd64) platform=linux-amd64 sum='{{SHA256_AMD64}}' ;;
    aarch64 | arm64) platform=linux-arm64 sum='{{SHA256_ARM64}}' ;;
    *) die "there is no agent for $(uname -m)." ;;
  esac
  case "${QITS_NODES_FILES:-}" in
    '') from="$url/join/nodes-agent/$version/$platform" ;;
    */join) from="$QITS_NODES_FILES/nodes-agent/$version/$platform" ;;
    *) from="$QITS_NODES_FILES/nodes-agent-$platform/$version" ;;
  esac
  case "$url $from" in
    'https://'*' https://'*) ;;
    *) die 'the line is not complete. Get it again with `qits nodes invite --node <this machine>`.' ;;
  esac
  case "$token" in
    *[!A-Za-z0-9_.=+/~-]*) die 'the token has a character that no token has. Copy the whole line again. Nothing was changed.' ;;
  esac
  key=
  case "$token" in
    qits_node_qk1.*'~'*)
      key="${token#qits_node_}"
      key="${key%%[~]*}"
      ;;
  esac
  [ -n "$token" ] || ( : </dev/tty ) 2>/dev/null ||
    die 'there is no token, and no terminal to ask for it. Get the whole line with `qits nodes invite --node <this machine>`, and paste it on this machine.'

  mkdir -p /usr/local/bin /srv
  file="$(mktemp /usr/local/bin/.nodes-agent.XXXXXX)"
  trap 'rm -f "$file"' EXIT
  trap 'exit 1' HUP INT TERM
  echo "Downloading the agent $version ..."
  if [ -n "$key" ]; then
    printf 'Qits-Key: %s\n' "$key" | fetch -H @- "$from" -o "$file"
  else
    fetch "$from" -o "$file"
  fi || die 'the download failed. Nothing was changed.'
  printf '%s  %s\n' "$sum" "$file" | sha256sum -c - >/dev/null 2>&1 ||
    die 'the download is not the file that was released. Nothing was changed. Run the line again: a new release may have come in between.'
  chmod 0755 "$file"
  if [ -n "$token" ]; then
    QITS_NODES_TOKEN="$token" "$file" join --url "$url" --audience "$audience" </dev/null
  else
    "$file" join --url "$url" --audience "$audience" </dev/tty
  fi
}

main "$@"
