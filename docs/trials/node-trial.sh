#!/bin/bash
# What only a real machine shows of the shared networks (docs/shared-networks.md, 13), in about two minutes: the watchdog of nodes-agent on this systemd, and
# the routes, the device and the TCP of this kernel. It says PASS or FAIL itself, and leaves nothing behind.
#
#   docs/trials/node-trial.sh                                    in a clone of this repository, with Go
#   docs/trials/node-trial.sh --way-back                         also `nodes-agent use off`, which every use of this node ends with, and which takes its
#                                                                nodes' network away for some seconds
#   docs/trials/node-trial.sh <service> <machine> <kerneltcp>    with programs that were built before: CGO_ENABLED=0 go test -c -o <program> for
#                                                                ./internal/agent/service, ./internal/agent/machine and ./internal/relay/kerneltcp
#
# Its units have names of their own and a program that only talks to systemd, and the tests of the kernel have a network namespace of their own. Without
# --way-back it touches neither nodes-agent and its files nor the network of the machine. It reads how the relay here does, if there is one.
#
# After the build everything is one command as root, and that is a unit of systemd: it goes on and takes everything away when this terminal is closed, and
# also when it is killed.
set -u
name=nodes-trial
PATH=$PATH:/usr/local/bin # sudo and systemd may leave it out
program=/usr/local/bin/$name
units=/run/systemd/system # gone after a restart of the machine, whatever happens here
cases="works silent before ended hangs swapped"

if [ "${1:-}" = undo ]; then
  for c in $cases; do
    systemctl kill -s KILL "$name-$c" 2>/dev/null # one of them is stopped, and would take long to end
    systemctl stop "$name-$c" 2>/dev/null
    systemctl reset-failed "$name-$c" 2>/dev/null
    rm -f "$units/$name-$c.service"
    rm -rf "/var/lib/private/$name-$c" "/var/lib/$name-$c"
  done
  rm -f "$program"
  systemctl daemon-reload
  # `use off` stops the agent for a moment, and this may have been killed just then.
  if [ -e "$2/ran" ] && ! systemctl is-active --quiet nodes-agent; then systemctl start nodes-agent; fi
  rm -rf "$2"
  exit 0
fi

if [ "${1:-}" != root ]; then
  back=no
  [ "${1:-}" = --way-back ] && { back=yes; shift; }
  repo=$(cd "$(dirname "$0")/../.." && pwd)
  [ "$(ps -p 1 -o comm=)" = systemd ] || { echo "this machine does not run systemd: nothing was done"; exit 2; }
  [ $# = 0 ] || [ $# = 3 ] || { echo "three programs, or none"; exit 2; }
  work=$(mktemp -d) || exit 2
  trap 'rm -rf "$work"' EXIT
  cp -- "$0" "$work/trial.sh" && cp -- "$repo/internal/agent/service/nodes-agent.service" "$work/unit" || { echo "the unit is not there: run this in the repository"; exit 2; }
  for p in agent/service agent/machine relay/kerneltcp; do
    if [ $# -gt 0 ]; then
      cp -- "$1" "$work/${p#*/}" && shift
    else
      (cd "$repo" && CGO_ENABLED=0 go test -c -o "$work/${p#*/}" "./internal/$p")
    fi || { echo "the programs are not there: nothing was done"; exit 2; }
  done
  echo "This takes two minutes, and goes on without this terminal."
  trap '[ -e "$work/began" ] || rm -rf "$work"' EXIT # once it runs, the unit takes it away
  sudo systemd-run --quiet --collect --wait --pipe --unit="$name-run" -p RuntimeMaxSec=600 -p "ExecStopPost=/bin/bash $work/trial.sh undo $work" \
    /bin/bash "$work/trial.sh" root "$work" "$back"
  rc=$?
  [ ! -d "$work" ] || [ -e "$work/began" ] || echo "it did not begin: nothing was done"
  exit $rc
fi

# From here on it is root, in a unit of its own.
trap '' PIPE # nobody may listen any more
work=$2 back=$3
: > "$work/began"
show() { systemctl show "$1" -p "$2" --value; }
agent="$(show nodes-agent MainPID) $(show nodes-agent NRestarts)"

# The unit as it is released, with another program and names of its own.
unit() { # <case> <mode of the program>
  sed -e "s|^ExecStart=.*|ExecStart=$program -test.run ^TestTheProgramOfTheTrial\$ -test.timeout 0|" -e '/^ExecStartPre=/d' \
    -e "s|^StateDirectory=.*|StateDirectory=$name-$1|" -e "s|^RuntimeDirectory=.*|RuntimeDirectory=$name-$1|" \
    -e "s|^\[Service\]|[Service]\nEnvironment=NODES_TRIAL=$2|" "$work/unit"
}
unit works works > "$work/works"
unit silent silent > "$work/silent"
unit before works | sed -e '/^NotifyAccess=/d' > "$work/before"
unit ended ended > "$work/ended"
unit hangs once > "$work/hangs"
unit swapped once > "$work/swapped"

install -m 0755 "$work/service" "$program" || exit 2
for c in $cases; do install -m 0644 "$work/$c" "$units/$name-$c.service" || exit 2; done
systemctl daemon-reload || exit 2
for c in $cases; do systemctl start "$name-$c" || { echo "RESULT: FAIL. systemd does not start $name-$c"; journalctl -n 20 --no-pager -u "$name-$c"; exit 1; }; done
sleep 15
watched=$(show "$name-works" WatchdogUSec)
systemctl restart "$name-swapped" # now one that never speaks, as after a way back to a program of before
swapped=$(show "$name-swapped" MainPID)
hung=$(show "$name-hangs" MainPID)
[ "${hung:-0}" -gt 1 ] && kill -STOP "$hung"

failed=0
check() { # <what> <true or false> <what was seen>
  if [ "$2" = true ]; then echo "PASS: $1"; else echo "FAIL: $1 ($3)"; failed=1; fi
}
is() { [ "$1" = "$2" ] && echo true || echo false; }
kernel() { # <what> <program>: a test that was skipped has shown nothing
  "$work/$2" -test.run Kernel -test.v -test.timeout 60s > "$work/$2.log" 2>&1
  local rc=$? passed skipped
  passed=$(grep -c '^--- PASS' "$work/$2.log")
  skipped=$(grep -c -- '--- SKIP' "$work/$2.log")
  check "$1" "$([ $rc = 0 ] && [ "$passed" -gt 0 ] && [ "$skipped" = 0 ] && echo true || echo false)" "$passed passed, $skipped skipped, end $rc"
  [ $failed = 0 ] || tail -n 30 "$work/$2.log"
}
kernel "this kernel takes the routes, the device and the connections of the agent" machine
kernel "this kernel carries the connections of the relay, which has given up its rights" kerneltcp
all=$(sysctl -n net.ipv4.conf.all.rp_filter)
for d in nodes0 qits0; do # the network of the nodes, and the old VPN
  own=$(sysctl -n "net.ipv4.conf.$d.rp_filter" 2>/dev/null) || continue
  most=$((own > all ? own : all))
  check "answers on $d pass while a use is withdrawn" "$([ $most != 1 ] && echo true || echo false)" "rp_filter is $most"
done
relay=$(command -v docker > /dev/null && docker ps -q --filter label=qits.nodes.relay | head -n 1)
if [ -n "$relay" ]; then
  check "the relay here runs with the TCP of the kernel" "$(docker logs "$relay" 2>&1 | grep -q 'the kernel carries the connections' && echo true || echo false)" "docker logs $relay"
  rights=$(awk '/^Cap(Eff|Prm):/ {print $2}' "/proc/$(docker inspect -f '{{.State.Pid}}' "$relay")/status" | sort -u)
  check "the relay here has no rights left" "$(is "$rights" 0000000000000000)" "$rights"
else
  echo "There is no relay here: nothing was looked at."
fi
sleep 100

restarts() { echo "$(show "$name-$1" ActiveState) $(show "$name-$1" NRestarts)"; }
check "the program has turned the watchdog on" "$(is "$watched" 30s)" "WatchdogUSec=$watched"
check "an agent that works is left alone" "$(is "$(restarts works)" "active 0")" "$(restarts works)"
check "a program that never speaks is left alone in the new unit" "$(is "$(restarts silent)" "active 0")" "$(restarts silent)"
check "the new program is left alone in the unit of before" "$(is "$(restarts before)" "active 0")" "$(restarts before)"
check "one that has turned the watchdog off is left alone" "$(is "$(restarts ended)" "active 0")" "$(restarts ended)"
check "one that hangs is ended and starts again, once" "$(is "$(restarts hangs)" "active 1")" "$(restarts hangs)"
check "after a change of the program nothing is left of the watchdog" "$(is "$(restarts swapped) $(show "$name-swapped" MainPID)" "active 0 $swapped")" "$(restarts swapped)"
now="$(show nodes-agent MainPID) $(show nodes-agent NRestarts)"
check "nodes-agent was not touched" "$(is "$now" "$agent")" "before $agent, now $now"
if [ "$back" = yes ]; then
  systemctl is-active --quiet nodes-agent && : > "$work/ran" # for undo
  said=$(nodes-agent use off 2>&1)
  rc=$?
  [ $rc -ge 128 ] || [ $rc = 0 ] || rm -f "$work/ran" # it failed, and was not killed: it may have left the agent off on purpose, so that the routes stay away
  for _ in $(seq 60); do
    sleep 1
    [ "$(show nodes-agent ActiveState)" = active ] && ip addr show nodes0 2>/dev/null | grep -q 'inet ' && break
  done
  check "the way back by hand works, and the agent comes back" "$([ $rc = 0 ] && [ "$(show nodes-agent ActiveState)" = active ] && ip addr show nodes0 2>/dev/null | grep -q 'inet ' && echo true || echo false)" "end $rc: $said"
fi
if [ $failed = 0 ]; then echo "RESULT: PASS"; else
  echo "RESULT: FAIL. The last lines of the units:"
  for c in $cases; do journalctl -n 8 --no-pager -u "$name-$c"; done
fi
exit $failed
