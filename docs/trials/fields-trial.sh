#!/bin/bash
# What nodes-70 promises of tmpfs, swap and the process sandbox, with a real Docker and its kernel: TestARealDocker (internal/agent/containers/runner) in a virtual machine
# with a Docker and a swap file of its own. It needs no root and no /dev/kvm, takes a few minutes, is ended after ten, and says PASS or FAIL.
#
#   docs/trials/fields-trial.sh <directory>
#
# The directory keeps the downloads for the next time, the same as those of vm-trial.sh. It needs Go, curl, dpkg-deb, 2 GB of memory and an amd64 machine with
# Debian 12, as in the containers of the agents.
set -u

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

work=$(mktemp -d "$dir/fields.XXXXXX") || exit 2
machine= clock=
# shellcheck disable=SC2329 # the trap calls it
finish() {
  [ -z "$machine" ] || kill "$machine" 2>/dev/null
  [ -z "$clock" ] || pkill -P "$clock" 2>/dev/null # else it is waited for
  wait
  if [ "${passed:-no}" = yes ]; then rm -rf "$work"; else rm -rf "$work"/{qemu,disk,seed}; echo "The logs are in $work"; fi
}
trap finish EXIT
trap 'exit 1' INT TERM
for p in "$dir"/host/*.deb; do dpkg-deb -x "$p" "$work/qemu" || exit 2; done
export LD_LIBRARY_PATH=$work/qemu/usr/lib/x86_64-linux-gnu:$work/qemu/lib/x86_64-linux-gnu

mkdir -p "$work/seed"
(cd "$repo" && CGO_ENABLED=0 LD_LIBRARY_PATH= go test -c -trimpath -ldflags '-s -w' -o "$work/seed/trial" ./internal/agent/containers/runner) || { echo "the program cannot be built"; exit 2; }
cp -r "$dir/vm" "$work/seed/"
printf 'instance-id: fields\nlocal-hostname: fields\n' > "$work/seed/meta-data"
cat > "$work/seed/user-data" <<'EOF'
#cloud-config
runcmd:
  - [sh, -c, "mkdir -p /seed && mount -o ro /dev/disk/by-label/CIDATA /seed; bash /seed/inside.sh > /dev/ttyS1 2>&1; poweroff"]
EOF
cat > "$work/seed/inside.sh" <<'EOF'
cp /seed/trial /root/trial && chmod +x /root/trial
dd if=/dev/zero of=/swap bs=1M count=512 2> /dev/null && chmod 600 /swap && mkswap /swap > /dev/null && swapon /swap || echo "no swap"
dpkg -i /seed/vm/*.deb > /root/dpkg.log 2>&1 || { echo "Docker cannot be installed"; tail -n 20 /root/dpkg.log; }
docker info > /dev/null 2>&1 || systemctl start docker
cd /root && NODES_REAL_DOCKER=/swap ./trial -test.run '^TestARealDocker$' -test.v -test.timeout 8m
echo "RESULT: $?"
EOF
"$work/qemu/usr/bin/qemu-img" create -q -f qcow2 -F qcow2 -b "$image" "$work/disk" || exit 2
"$work/qemu/usr/bin/qemu-system-x86_64" -L "$work/qemu/usr/share/qemu" -L "$work/qemu/usr/share/seabios" \
  -accel tcg,thread=multi,tb-size=128 -cpu qemu64 -smp 4 -m 1536 -nodefaults -no-reboot -display none -vga std \
  -serial "file:$work/console" -serial "file:$work/log" -drive "file=$work/disk,if=virtio,cache=unsafe" \
  -drive "file.driver=vvfat,file.dir=$work/seed,file.label=CIDATA,format=raw,if=virtio,read-only=on" -nic user,model=virtio > "$work/qemu.log" 2>&1 &
machine=$!
echo "The machine starts: $work/log"
(sleep 600 && kill $machine) 2>/dev/null &
clock=$!
wait $machine
machine=
pkill -P $clock 2>/dev/null
grep -aE '^(Docker |no swap|RESULT)|^ *(---|[a-z_]+\.go:)' "$work/log" | cut -c1-600
if grep -aq '^RESULT: 0' "$work/log" && grep -aq '^--- PASS: TestARealDocker' "$work/log"; then passed=yes; echo PASS; else echo FAIL; exit 1; fi
