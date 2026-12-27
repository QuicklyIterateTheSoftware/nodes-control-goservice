#!/bin/bash
# The shared networks (docs/shared-networks.md, 13) on two real machines, which are virtual: with a kernel, a systemd and a Docker of their own, the agent
# of this clone, and the control service of the tests. It needs no root and no /dev/kvm, takes about ten minutes, and says PASS or FAIL.
#
#   docs/trials/vm-trial.sh <directory>
#
# The directory keeps the downloads (about 400 MB, vm-trial.sums has their checksums) for the next time. Everything else in it goes when it ends, but for the
# logs of one that failed. What the tests of this repository always use stays too: the caches of Go, and the Postgres of pgtest in ~/.cache/qits-pgtest.
# It needs Go, curl, dpkg-deb, 3 GB of memory and an amd64 machine with Debian 12, as in the containers of the agents.
#
# Two machines have one network between them. `sharer` has a swarm, in which its agent makes the network shop and one service, and it shares shop. `user` runs
# node-trial.sh, and then uses shop: a download, an agent that hangs during a trial, and one that hangs while the use is on.
set -u

if [ "${1:-}" != inside ]; then
  [ $# = 1 ] || { echo "usage: $0 <directory for the downloads>"; exit 2; }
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
  work=$(mktemp -d "$dir/run.XXXXXX") || exit 2
  children=
  # shellcheck disable=SC2329 # the trap calls it
  finish() {
    [ -z "$children" ] || kill $children 2>/dev/null
    wait
    if [ "${passed:-no}" = yes ]; then rm -rf "$work"; else rm -rf "$work"/{qemu,disk-*,seed-*,token-*,programs,control,relay.gz,web}; echo "The logs are in $work"; fi
  }
  trap finish EXIT
  trap 'exit 1' INT TERM
  for p in "$dir"/host/*.deb; do dpkg-deb -x "$p" "$work/qemu" || exit 2; done
  libraries=$work/qemu/usr/lib/x86_64-linux-gnu:$work/qemu/lib/x86_64-linux-gnu
  if LD_LIBRARY_PATH=$libraries ldd "$work/qemu/usr/bin/qemu-system-x86_64" | grep 'not found'; then echo "QEMU does not run here"; exit 2; fi

  mkdir "$work/programs" "$work/web"
  cat > "$work/web/main.go" <<'EOF'
package main

import "net/http"

func main() { panic(http.ListenAndServe(":443", http.FileServer(http.Dir("/")))) }
EOF
  (
    # The agent has the relay in it, as in docker/Dockerfile, but nothing is written into the clone.
    cd "$repo" && export CGO_ENABLED=0 && go build -trimpath -ldflags '-s -w' -o "$work/relay" ./cmd/nodes-relay && gzip -n9 "$work/relay" &&
      printf '{"Replace": {"%s": "%s"}}' "$repo/internal/agent/containers/relays/program/nodes-relay.gz" "$work/relay.gz" > "$work/overlay" &&
      go build -trimpath -overlay "$work/overlay" -o "$work/programs/nodes-agent" ./cmd/nodes-agent && go build -o "$work/programs/web" "$work/web/main.go" &&
      for p in agent/service agent/machine relay/kerneltcp endtoend; do go test -c -trimpath -ldflags '-s -w' -o "$work/programs/${p#*/}" "./internal/$p" || exit 1; done
  ) || { echo "the programs cannot be built"; exit 2; }
  mv "$work/programs/endtoend" "$work/control"
  (cd "$repo/internal/endtoend" && NODES_VM=$work exec "$work/control" -test.run '^TestTheVirtualMachines$' -test.v -test.timeout 30m) > "$work/control.log" 2>&1 &
  control=$!
  children=$control
  until [ -e "$work/port" ]; do
    kill -0 $control 2>/dev/null || { cat "$work/control.log"; echo "RESULT: FAIL. The control service does not start"; exit 1; }
    sleep 1
  done

  boot() { # <name> <number> <other> <MiB>
    local seed="$work/seed-$1" near="$work/lan-$1" far="$work/lan-$3"
    mkdir -p "$seed/repo/docs/trials" "$seed/repo/internal/agent/service"
    cp "$work"/programs/* "$work/ca.pem" "$work/port" "$seed/"
    cp "$work/token-$1" "$seed/token"
    cp "$repo"/docs/trials/*.sh "$seed/repo/docs/trials/"
    cp "$repo/internal/agent/service/nodes-agent.service" "$seed/repo/internal/agent/service/"
    [ "$1" != sharer ] || cp -r "$dir/vm" "$seed/docker"
    printf 'instance-id: %s\nlocal-hostname: %s\n' "$1" "$1" > "$seed/meta-data"
    # Its own serial line: the login on the first one takes that away from everybody else.
    cat > "$seed/user-data" <<EOF
#cloud-config
runcmd:
  - [sh, -c, "mkdir -p /seed && mount -o ro /dev/disk/by-label/CIDATA /seed; bash /seed/repo/docs/trials/vm-trial.sh inside $1 $2 > /dev/ttyS1 2>&1"]
EOF
    LD_LIBRARY_PATH=$libraries "$work/qemu/usr/bin/qemu-img" create -q -f qcow2 -F qcow2 -b "$image" "$work/disk-$1" || return 1
    LD_LIBRARY_PATH=$libraries "$work/qemu/usr/bin/qemu-system-x86_64" -L "$work/qemu/usr/share/qemu" -L "$work/qemu/usr/share/seabios" \
      -accel tcg,thread=multi,tb-size=128 -cpu qemu64 -smp 2 -m "$4" -nodefaults -no-reboot -display none -vga std \
      -serial "file:$work/$1.console" -serial "file:$work/$1.log" -drive "file=$work/disk-$1,if=virtio,cache=unsafe" \
      -drive "file.driver=vvfat,file.dir=$seed,file.label=CIDATA,format=raw,if=virtio,read-only=on" \
      -nic "user,model=virtio,mac=52:54:00:00:01:0$2" \
      -netdev "dgram,id=lan,local.type=unix,local.path=$near,remote.type=unix,remote.path=$far" -device "virtio-net-pci,netdev=lan,mac=52:54:00:00:02:0$2" \
      > "$work/$1.qemu" 2>&1 &
    children="$children $!"
  }
  boot user 1 sharer 1024 && boot sharer 2 user 1536 || exit 2
  echo "The machines start. This takes about ten minutes: $work/*.log"
  (
    while sleep 5; do for c in ${children#* }; do kill -0 "$c" 2>/dev/null || { : > "$work/over"; exit; }; done; done
  ) &
  children="$children $!"
  wait $control
  rc=$?
  for n in user sharer; do
    echo "== $n"
    grep -aE '^(VM|PASS|FAIL|RESULT)' "$work/$n.log"
    grep -aq '^RESULT: PASS' "$work/$n.log" && ! grep -aqE '^(FAIL|VM: FAIL)' "$work/$n.log" || rc=1
  done
  if [ $rc = 0 ]; then
    passed=yes
    echo "RESULT: PASS"
  else
    grep -aE '^ +(vm_test|testkit)' "$work/control.log" | tail -n 5
    echo "RESULT: FAIL"
  fi
  exit $rc
fi

# From here on it is root in a virtual machine.
node=$2
say() { echo "VM: $*"; }
at() { cut -d. -f1 /proc/uptime; }
patiently() { # <seconds> <command ...>
  local end=$(($(at) + $1))
  shift
  until "$@"; do
    [ "$(at)" -lt $end ] || return 1
    sleep 1
  done
}
must() { # <what> <seconds> <command ...>
  local what=$1 since
  since=$(at)
  shift
  if patiently "$@"; then echo "PASS: $what ($(($(at) - since)) s)"; else
    say "FAIL: $what"
    nodes-agent status
    journalctl -n 40 --no-pager -u nodes-agent -u nodes-agent-docker
    exit 1
  fi
}

ip route del default # it needs nothing of the world
lan=$(basename "$(grep -l "52:54:00:00:02:0$3" /sys/class/net/*/address | xargs dirname)")
ip addr add "192.168.77.$3/24" dev "$lan" && ip link set "$lan" up
echo "10.0.2.2 nodes.example.org" >> /etc/hosts
iptables -t nat -A OUTPUT -d 10.0.2.2 -p tcp --dport 443 -j DNAT --to-destination "10.0.2.2:$(cat /seed/port)"
cat /seed/ca.pem >> /etc/ssl/certs/ca-certificates.crt
cp -r /seed/repo /root/repo
for p in service machine kerneltcp nodes-agent; do install -m 0755 "/seed/$p" "/root/$p"; done
trial() { bash /root/repo/docs/trials/node-trial.sh "$@" /root/service /root/machine /root/kerneltcp; }

if [ "$node" = sharer ]; then
  dpkg -i /seed/docker/*.deb > /root/dpkg.log 2>&1 || { say "FAIL: Docker cannot be installed"; tail -n 20 /root/dpkg.log; exit 1; }
  docker info > /dev/null 2>&1 || systemctl start docker
  docker swarm init --advertise-addr "192.168.77.$3" > /dev/null || { say "FAIL: no swarm"; exit 1; }
fi
/root/nodes-agent join --url https://nodes.example.org --token-file /seed/token || true # the other machine may not be there yet
must "the agent runs" 60 systemctl is-active --quiet nodes-agent

if [ "$node" = sharer ]; then
  say "the swarm is there"
  # shellcheck disable=SC2329 # must calls it
  served() { [ "$(docker service ls --format '{{.Replicas}}')" = 1/1 ]; }
  must "the service runs" 180 served
  say "the network is there"
  # shellcheck disable=SC2329
  relayed() { [ -n "$(docker ps -q --filter label=qits.nodes.relay)" ]; }
  must "the relay runs" 180 relayed
  sleep 10
  trial
  say "done"
  exit
fi

trial --way-back
routes() { ip route show dev nodes0 | grep -c '^172\.16\.32\.'; }
# shellcheck disable=SC2329
used() { [ "$(routes)" = 2 ]; }
# shellcheck disable=SC2329
unused() { [ "$(routes)" = 0 ]; }
# shellcheck disable=SC2329
confirmed() { grep -q '"on"' /var/lib/private/nodes-agent/uses.json; }
service=172.16.32.2 # what a swarm gives its first service
# shellcheck disable=SC2329
download() { curl -fsS -m 60 "http://$service:443/web" 2>/dev/null | cmp -s - /seed/web; }
restarts() { systemctl show nodes-agent -p NRestarts --value; }
hang() { # systemd has to end it: 30 s, 5 more to say where it hangs, and the start
  local before
  before=$(restarts)
  kill -STOP "$(systemctl show nodes-agent -p MainPID --value)"
  # shellcheck disable=SC2329
  again() { [ "$(restarts)" -gt "$before" ]; }
  must "$1" 90 again
}
say "ready for a use"
must "a trial makes the routes" 180 used
must "a file of 8 MB comes whole through tunnel, relay and swarm" 60 download
hang "systemd ends an agent that hangs during a trial"
must "its routes are gone" 5 unused
sleep 20
must "and stay away" 1 unused
say "the agent hung during the trial, and the routes went"
must "the use is confirmed" 300 confirmed
must "and has its routes" 10 used
must "a file comes whole" 60 download
hang "systemd ends an agent that hangs while the use is on"
must "the routes come back" 90 used
must "and a file comes whole" 60 download
say "the agent hung while the use was on, and the routes came back"
must "without the use the routes are gone" 180 unused
say "the routes are gone"
