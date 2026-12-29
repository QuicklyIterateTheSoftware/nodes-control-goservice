#!/bin/bash
# Makes ready what update-trial.sh needs: QEMU, a disk with Docker on it, good and bad agents of this clone, and the program of the trial (docs/trials/update-trial.md).
#
#   docs/trials/update-build.sh <directory>
#
# The first time it downloads about 400 MB, checked against vm-trial.sums, and starts a virtual machine once to prepare the disk. Later it only builds the programs
# again, which is needed after each change of this clone. It needs no root and no /dev/kvm, but Go, Python, curl, dpkg-deb and an amd64 machine with Debian 12.
#
#   DOWNLOADS=<directory>  where the downloads are kept: <directory> without it. That of vm-trial.sh has the same ones
#   QEMU=<directory>       where QEMU is unpacked: <directory>/qemu without it
#   BEFORE=<directory>     a clone of another version that has the updater, such as the live one: for before-* and live-*
#   TODAY=<directory>      a clone of the version from which a node comes to this one: for today-*
#   OLD, NEXT=<directory>  the same for a node from before /etc/nodes-agent/control.json, and for one of the release after TODAY: for old-* and next-*
#   SCRIPT=<file>          the text of AgentScript in qits-system-runner-godaemon: for today-*, old-*, next-* and runner-*
set -u
[ $# = 1 ] || { echo "usage: $0 <directory>"; exit 2; }
repo=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p "$1" && dir=$(cd "$1" && pwd) || exit 2
downloads=${DOWNLOADS:-$dir} && mkdir -p "$downloads" && downloads=$(cd "$downloads" && pwd) || exit 2
qemu=$dir/qemu
if [ -n "${QEMU:-}" ]; then # update-trial.sh finds it by the link
  [ -L "$qemu" ] || [ ! -e "$qemu" ] || { echo "$qemu is there already"; exit 2; }
  mkdir -p "$QEMU" && ln -sfn "$(cd "$QEMU" && pwd)" "$qemu" || exit 2
fi
exec 9> "$dir/lock"
flock -n 9 || { echo "a trial runs in $dir"; exit 2; }
while read -r sum part url; do
  case "$sum" in '#'*) continue ;; esac
  mkdir -p "$downloads/$part"
  file="$downloads/$part/$(basename "$url")"
  echo "$sum  $file" | sha256sum -c --status 2>/dev/null && continue
  curl -fsSL --retry 3 -o "$file" "$url" && echo "$sum  $file" | sha256sum -c --quiet || { rm -f "$file"; echo "not downloaded: $url"; exit 2; }
done < "$repo/docs/trials/vm-trial.sums"
image=$downloads/image/$(basename "$(awk '$2 == "image" {print $3}' "$repo/docs/trials/vm-trial.sums")")

if [ ! -e "$qemu/whole" ]; then
  for p in "$downloads"/host/*.deb; do dpkg-deb -x "$p" "$qemu" || exit 2; done
  : > "$qemu/whole"
fi
libraries=$qemu/usr/lib/x86_64-linux-gnu:$qemu/lib/x86_64-linux-gnu
if LD_LIBRARY_PATH=$libraries ldd "$qemu/usr/bin/qemu-system-x86_64" | grep 'not found'; then echo "QEMU does not run here"; exit 2; fi

# The programs. A bad one is this clone with one line that is another one; nothing is written into the clone.
mkdir -p "$dir/programs" "$dir/seed" "$dir/patched"
rm -f "$dir/programs"/* "$dir/seed"/* # also those of a version that is not given this time
: > "$dir/programs/list"
(cd "$repo" && CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' -o "$dir/patched/relay" ./cmd/nodes-relay && gzip -n9 < "$dir/patched/relay" > "$dir/patched/relay.gz" &&
  CGO_ENABLED=0 go build -trimpath -o "$dir/seed/guest" ./docs/trials/guest && go test -c -trimpath -o "$dir/programs/trial" ./internal/endtoend) || exit 2
number=0
agent() { # <name> <clone> [<file> <what is in it once> <what is there instead> ...]
  local version build replace
  number=$((number + 1))
  version=${VERSION:-2026.1229.$number}
  build=$(echo "$1" | sha256sum | cut -d' ' -f1)
  replace="\"$2/internal/agent/containers/relays/program/nodes-relay.gz\": \"$dir/patched/relay.gz\""
  if [ "$1" != base ] && [ "$1" != today ] && [ "$1" != before ] && [ "$1" != old ] && [ "$1" != next ]; then # units of its own, so that it shows which ones are there
    for u in nodes-agent nodes-agent-docker; do
      { cat "$2/internal/agent/service/$u.service"; echo "# of $1"; } > "$dir/patched/$1.$u"
      replace="$replace, \"$2/internal/agent/service/$u.service\": \"$dir/patched/$1.$u\""
    done
  fi
  if [ $# -ge 5 ]; then
    python3 - "$2/$3" "$dir/patched/$1.go" "${@:4}" <<'PY' || { echo "$1 cannot be made"; exit 2; }
import sys
text = open(sys.argv[1]).read()
for old, new in zip(sys.argv[3::2], sys.argv[4::2]):
    assert text.count(old) == 1, old
    text = text.replace(old, new)
open(sys.argv[2], "w").write(text)
PY
    replace="$replace, \"$2/$3\": \"$dir/patched/$1.go\""
  fi
  if [ -n "${UPDATES:-}" ]; then # a sed script for the unit of the updates
    sed "$UPDATES" "$2/internal/agent/service/nodes-agent-update.service" > "$dir/patched/$1.nodes-agent-update"
    cmp -s "$2/internal/agent/service/nodes-agent-update.service" "$dir/patched/$1.nodes-agent-update" && { echo "$1 has no other unit"; exit 2; }
    replace="$replace, \"$2/internal/agent/service/nodes-agent-update.service\": \"$dir/patched/$1.nodes-agent-update\""
  fi
  echo "{\"Replace\": {$replace}}" > "$dir/patched/$1.json"
  (cd "$2" && CGO_ENABLED=0 go build -trimpath -buildvcs=false -overlay "$dir/patched/$1.json" -ldflags "-s -w -X main.version=$version -X main.build=nodes-agent-build:$build" \
    -o "$dir/programs/$1" ./cmd/nodes-agent) || { echo "$1 cannot be built"; exit 2; }
  echo "$1 $version $build" >> "$dir/programs/list"
}
starts='	log.Info("the agent starts", "version", version, "build", build)'
runs='	return agent.Run(ctx, agent.Options{StateDir: state, RuntimeDir: runtime, Version: version, Log: log})'
main=cmd/nodes-agent/main.go
agent base "$repo"
VERSION=2026.1231.1 agent peer "$repo"
agent good "$repo"
agent better "$repo"
agent ends "$repo" $main "$starts" "$starts; os.Exit(3)"
agent hangs "$repo" $main "$starts" "$starts; time.AfterFunc(40*time.Second, func() { _ = syscall.Kill(os.Getpid(), syscall.SIGSTOP) })"
agent hangslate "$repo" $main "$starts" "$starts; time.AfterFunc(87*time.Second, func() { _ = syscall.Kill(os.Getpid(), syscall.SIGSTOP) })"
agent mute "$repo" $main "$starts" "$starts; time.Sleep(time.Hour)"
agent late "$repo" $main "$starts" "$starts; time.AfterFunc(75*time.Second, func() { os.Exit(3) })"
agent nocontact "$repo" $main "$runs" '	return agent.Run(ctx, agent.Options{StateDir: state, RuntimeDir: runtime, Version: version, Log: log, HTTP: &http.Client{Transport: refuses{}}})
}

type refuses struct{}

func (refuses) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("this agent is a bad one")'
agent noreach "$repo" $main "$runs" '	return agent.Run(ctx, agent.Options{StateDir: state, RuntimeDir: runtime, Version: version, Log: log, Bind: func() conn.Bind { return sends{conn.NewDefaultBind()} }})
}

type sends struct{ conn.Bind }

func (sends) Send([][]byte, conn.Endpoint) error { return nil }

func init() {' \
  '	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"' '	"golang.zx2c4.com/wireguard/conn"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"'
agent dockerends "$repo" cmd/nodes-agent/docker.go '	log.Info("the agent for containers starts", "version", version, "build", build)' '	os.Exit(3)'
agent checkbad "$repo" $main '			err = update.Check(ctx, updateOptions(errs, s))' '			err = errors.New("this agent is a bad one")'
# Those whose updater does not work: its trial fails or hangs, its unit takes a right from it that it needs, or it passes the trial and ends at each start.
updates=internal/agent/update/update.go
tries='	if u.keeper, err = identify(u.staged()); err != nil {'
agent updbad "$repo" $updates "$tries" "	if true {
		return errors.New(\"this updater is a bad one\")
	}
$tries"
agent updhangs "$repo" $updates "$tries" "	time.Sleep(time.Hour)
$tries"
agent impatient "$repo" $updates '	late = 30 * time.Minute' '	late = 2 * time.Minute' # it waits two minutes for Docker, and not thirty
UPDATES='/^ReadWritePaths=/d' agent updunit "$repo"
agent updends "$repo" $updates '	u.lives(u.life.Starts + 1)' '	u.lives(u.life.Starts + 1)
	os.Exit(3)'
# Those that say in the journal when they are tried as the updater. The try of two of them takes 17 s after its look at the installed program, of 30 that it has.
says=('	if u.keeper, err = identify(u.staged()); err != nil {' '	fmt.Fprintln(os.Stderr, "A TRY BEGINS OF "+u.Build)
	if u.keeper, err = identify(u.staged()); err != nil {'
  '	return ctx.Err()
}

// nothing is a disk' '	fmt.Fprintln(os.Stderr, "A TRY ENDS WELL OF "+u.Build)
	return ctx.Err()
}

// nothing is a disk')
rest='	u.own, u.Disk, u.Door = true, nothing{},'
waits='	fmt.Fprintln(os.Stderr, "A TRY WAITS OF "+u.Build)
	time.Sleep(17 * time.Second)'
agent trygood "$repo" $updates "${says[@]}"
agent tryslow "$repo" $updates "${says[@]}" "$rest" "$waits
$rest"
agent tryfails "$repo" $updates "${says[@]}" "$rest" "$waits
	if true {
		return errors.New(\"this try fails, as it has to\")
	}
$rest"
# Its try is over and its program the kept one; it stays there, before it writes the unit, and a stop ends it at that very place.
agent trylate "$repo" internal/agent/service/updater.go '	if err := write(path, bytes.NewReader(updateUnit), 0o644); err != nil {' '	signal.Reset(syscall.SIGTERM)
	fmt.Fprintln(os.Stderr, "A TRY WAITS OF trylate, which is over")
	time.Sleep(3 * time.Minute)
	if err := write(path, bytes.NewReader(updateUnit), 0o644); err != nil {' '	"syscall"' '	"os/signal"
	"syscall"'
seeds="base good peer ends updbad updends impatient trygood tryslow tryfails trylate"
[ -z "${BEFORE:-}" ] || { agent beforeends "$(cd "$BEFORE" && pwd)" $main "$starts" "$starts; os.Exit(3)"; seeds="$seeds beforeends"; }
[ -z "${TODAY:-}" ] || { agent today "$(cd "$TODAY" && pwd)"; seeds="$seeds today"; }
[ -z "${OLD:-}" ] || { agent old "$(cd "$OLD" && pwd)"; seeds="$seeds old"; }
[ -z "${NEXT:-}" ] || { agent next "$(cd "$NEXT" && pwd)"; seeds="$seeds next"; }
[ -z "${BEFORE:-}" ] || { agent before "$(cd "$BEFORE" && pwd)"; seeds="$seeds before"; }
cp "$repo/docs/trials/guest/boot.sh" "$dir/seed/"
for p in $seeds; do cp "$dir/programs/$p" "$dir/seed/"; done
[ -z "${SCRIPT:-}" ] || cp "$SCRIPT" "$dir/seed/runner.sh" # AgentScript of qits-system-runner-godaemon
git -C "$repo" describe --always --dirty --abbrev=12 --exclude "*" > "$dir/programs/commit" || exit 2 # results.tsv says it
git -C "$repo" log -1 --format=%s > "$dir/programs/what"

machine() { # <disk> <seed>: only for the preparation; the trial starts its own
  LD_LIBRARY_PATH=$libraries timeout 1100 "$qemu/usr/bin/qemu-system-x86_64" -L "$qemu/usr/share/qemu" -L "$qemu/usr/share/seabios" \
    -accel tcg,thread=multi,tb-size=96 -cpu qemu64 -smp 2 -m 768 -nodefaults -no-reboot -display none -vga std -serial "file:$dir/prepare.console" \
    -serial "file:$dir/prepare.log" -drive "file=$1,if=virtio,cache=unsafe" \
    -drive "file.driver=vvfat,file.dir=$2,file.label=CIDATA,format=raw,if=virtio,read-only=on" -nic user,model=virtio,mac=52:54:00:00:01:01
}
img() { LD_LIBRARY_PATH=$libraries "$qemu/usr/bin/qemu-img" "$@"; }
if [ ! -e "$dir/prepared.qcow2" ]; then
  echo "A disk with Docker is prepared, which takes some minutes: $dir/prepare.log"
  mkdir -p "$dir/first" && cp -r "$downloads/vm" "$dir/first/docker"
  printf 'instance-id: update\nlocal-hostname: node\n' > "$dir/first/meta-data"
  cat > "$dir/first/user-data" <<'YAML'
#cloud-config
runcmd:
  - [sh, -c, "mkdir -p /mnt/first && mount -o ro /dev/disk/by-label/CIDATA /mnt/first; bash /mnt/first/prepare.sh > /dev/ttyS1 2>&1; poweroff"]
YAML
  cat > "$dir/first/prepare.sh" <<'SH'
set -eux
dpkg -i /mnt/first/docker/*.deb
mkdir -p /seed
echo '/dev/disk/by-label/CIDATA /seed vfat ro 0 0' >> /etc/fstab
unit() { cat > "/etc/systemd/system/$1.service"; systemctl enable "$1"; }
unit trial-net <<'U'
[Unit]
RequiresMountsFor=/seed
Wants=network-online.target
After=network-online.target
Before=docker.service nodes-agent.service nodes-agent-docker.service nodes-agent-update.service
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/bash /seed/boot.sh
[Install]
WantedBy=multi-user.target
U
unit trial-guest <<'U'
[Unit]
RequiresMountsFor=/seed
[Service]
ExecStart=/seed/guest serve
Restart=always
[Install]
WantedBy=multi-user.target
U
cat > /etc/systemd/system/trial-peer.service <<'U'
[Unit]
After=trial-net.service
Requires=trial-net.service
[Service]
NetworkNamespacePath=/run/netns/peer
Environment=NODES_AGENT_URL=https://nodes.example.org NODES_AGENT_TOKEN_FILE=/seed/token-peer
Environment=STATE_DIRECTORY=/var/lib/trial-peer RUNTIME_DIRECTORY=/run/trial-peer
ExecStartPre=/bin/mkdir -m 0700 -p /var/lib/trial-peer /run/trial-peer
ExecStart=/seed/base run
Restart=always
RestartSec=2
[Install]
WantedBy=multi-user.target
U
systemctl enable trial-peer
systemctl mask apt-daily.timer apt-daily-upgrade.timer unattended-upgrades.service man-db.timer
sed -i 's/^#*Storage=.*/Storage=persistent/' /etc/systemd/journald.conf || true
mkdir -p /var/log/journal /etc/systemd/journald.conf.d
printf '[Journal]\nStorage=persistent\nSyncIntervalSec=2s\nRateLimitBurst=0\n' > /etc/systemd/journald.conf.d/trial.conf
touch /etc/cloud/cloud-init.disabled
sync
echo PREPARED
SH
  img create -q -f qcow2 -F qcow2 -b "$image" "$dir/preparing.qcow2" && machine "$dir/preparing.qcow2" "$dir/first"
  grep -aq '^PREPARED' "$dir/prepare.log" || { tail -n 20 "$dir/prepare.log"; echo "the disk cannot be prepared"; exit 2; }
  mv "$dir/preparing.qcow2" "$dir/prepared.qcow2"
fi

echo "READY: $(cat "$dir/programs/commit"), $(wc -l < "$dir/programs/list") agents"
