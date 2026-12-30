#!/bin/bash
# The promise of nodes-72 with a real Swarm: a service of qits-deployments keeps its tasks when the agent takes it over and gets the same definition. It runs
# TestARealSwarmKeepsTheTasks (internal/agent/containers/services) in a virtual machine with a Docker of its own. It needs no root and no /dev/kvm, and says PASS or FAIL.
#
#   docs/trials/swarm-trial.sh <directory> [created|updated|networks|rollback]
#
# Each half takes a few minutes: services as they were created, and services that had a second version. Without a second argument it is both. A half that
# takes longer than ten minutes is ended.
#
# networks is another trial (nodes-74), TestARealSwarmLetsNetworksGo (internal/agent/containers/cleanup): the cleanup removes a network that nobody uses, and none that a service or a
# container of somebody else has, also a stopped one.
#
# rollback is a third one (nodes-140), TestARealSwarmRollsBack (internal/agent/containers/services): versions that fail, stop-first, with one task and with three. At each `rolled-back` the old
# version runs, and one that cannot start again gives `failed`. The log says how often Swarm completed its rollback before the old version ran: that is a race, and 0 is no fault.
# It may take twenty minutes.
#
# The directory keeps the downloads for the next time, the same as those of vm-trial.sh. It needs Go, curl, dpkg-deb, 2 GB of memory and an amd64 machine with
# Debian 12, as in the containers of the agents.
set -u

case "${2:-}" in ''|created|updated|networks|rollback) ;; *) set -- ;; esac
[ $# = 1 ] || [ $# = 2 ] || { echo "usage: $0 <directory for the downloads> [created|updated|networks|rollback]"; exit 2; }
half=${2:-.*}
package=services trial=TestARealSwarmKeepsTheTasks run="^TestARealSwarmKeepsTheTasks\$/^$half\$"
[ "${2:-}" != networks ] || package=cleanup trial=TestARealSwarmLetsNetworksGo run='^TestARealSwarmLetsNetworksGo$'
[ "${2:-}" != rollback ] || trial=TestARealSwarmRollsBack run='^TestARealSwarmRollsBack$'
repo=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p "$1" && dir=$(cd "$1" && pwd) || exit 2
while read -r sum part url; do
  case "$sum" in '#'*) continue ;; esac
  mkdir -p "$dir/$part"
  file="$dir/$part/$(basename "$url")"
  echo "$sum  $file" | sha256sum -c --status 2>/dev/null && continue
  curl -fsSL --retry 3 -o "$file" "$url" && echo "$sum  $file" | sha256sum -c --quiet || { rm -f "$file"; echo "not downloaded: $url"; exit 2; }
done < "$repo/docs/trials/vm-trial.sums"
image=$dir/image/$(basename "$(awk '$2 == "image" {print $3}' "$repo/docs/trials/vm-trial.sums")")

work=$(mktemp -d "$dir/swarm.XXXXXX") || exit 2
machine=
# shellcheck disable=SC2329 # the trap calls it
finish() {
  [ -z "$machine" ] || kill "$machine" 2>/dev/null
  wait
  if [ "${passed:-no}" = yes ]; then rm -rf "$work"; else rm -rf "$work"/{qemu,disk,seed,shell}; echo "The logs are in $work"; fi
}
trap finish EXIT
trap 'exit 1' INT TERM
for p in "$dir"/host/*.deb; do dpkg-deb -x "$p" "$work/qemu" || exit 2; done
export LD_LIBRARY_PATH=$work/qemu/usr/lib/x86_64-linux-gnu:$work/qemu/lib/x86_64-linux-gnu

mkdir -p "$work/shell" "$work/seed"
cat > "$work/shell/main.go" <<'EOF'
// The only program of the images: as `sh -c` it succeeds at once, as each health check, with FAIL in its environment it fails, and else it waits until it has to stop.
package main

import (
	"os"
	"os/signal"
	"syscall"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-c" {
		return
	}
	if os.Getenv("FAIL") != "" {
		println("this version fails")
		os.Exit(1)
	}
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM, os.Interrupt)
	<-c
}
EOF
(
  cd "$repo" && export CGO_ENABLED=0 LD_LIBRARY_PATH= && go build -trimpath -ldflags '-s -w' -o "$work/seed/shell" "$work/shell/main.go" &&
    go test -c -trimpath -ldflags '-s -w' -o "$work/seed/trial" "./internal/agent/containers/$package"
) || { echo "the programs cannot be built"; exit 2; }
cp -r "$repo/internal/agent/containers/services/testdata" "$dir/vm" "$work/seed/"
printf 'instance-id: swarm\nlocal-hostname: swarm\n' > "$work/seed/meta-data"
cat > "$work/seed/user-data" <<'EOF'
#cloud-config
runcmd:
  - [sh, -c, "mkdir -p /seed && mount -o ro /dev/disk/by-label/CIDATA /seed; bash /seed/inside.sh > /dev/ttyS1 2>&1; poweroff"]
EOF
cat > "$work/seed/inside.sh" <<EOF
systemctl disable --now systemd-resolved # it has port 53, as one of the services wants
mkdir -p /root/trial && cp -r /seed/shell /seed/trial /seed/testdata /root/trial/ && chmod +x /root/trial/shell /root/trial/trial
dpkg -i /seed/vm/*.deb > /root/dpkg.log 2>&1 || { echo "Docker cannot be installed"; tail -n 20 /root/dpkg.log; }
docker info > /dev/null 2>&1 || systemctl start docker
docker version --format 'Docker {{.Server.Version}}'
docker swarm init --advertise-addr "\$(ip -4 -o addr show scope global | awk '{print \$4; exit}' | cut -d/ -f1)" > /dev/null || echo "no swarm"
cd /root/trial && tar -c shell | docker import --change 'CMD ["/shell"]' - trial:1 > /dev/null
NODES_REAL_SWARM=/root/trial/shell ./trial -test.run '$run' -test.v -test.timeout 20m
echo "RESULT: \$?"
docker service ls
EOF
"$work/qemu/usr/bin/qemu-img" create -q -f qcow2 -F qcow2 -b "$image" "$work/disk" || exit 2
"$work/qemu/usr/bin/qemu-system-x86_64" -L "$work/qemu/usr/share/qemu" -L "$work/qemu/usr/share/seabios" \
  -accel tcg,thread=multi,tb-size=128 -cpu qemu64 -smp 4 -m 1536 -nodefaults -no-reboot -display none -vga std \
  -serial "file:$work/console" -serial "file:$work/log" -drive "file=$work/disk,if=virtio,cache=unsafe" \
  -drive "file.driver=vvfat,file.dir=$work/seed,file.label=CIDATA,format=raw,if=virtio,read-only=on" -nic user,model=virtio > "$work/qemu.log" 2>&1 &
machine=$!
echo "The machine starts: $work/log"
(sleep $([ $# = 2 ] && [ "$2" != rollback ] && echo 600 || echo 1200) && kill $machine) 2>/dev/null &
clock=$!
wait $machine
machine=
pkill -P $clock 2>/dev/null
grep -aE '^(Docker |no swarm|RESULT)|^ *(---|[a-z_]+\.go:)' "$work/log" | cut -c1-600
if grep -aq '^RESULT: 0' "$work/log" && grep -aq "^--- PASS: $trial" "$work/log"; then passed=yes; echo PASS; else echo FAIL; exit 1; fi
