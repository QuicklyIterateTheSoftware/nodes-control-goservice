#!/bin/bash
# The watchdog of nodes-agent on a real systemd, in about two minutes. It says PASS or FAIL itself, and leaves nothing behind.
#
#   docs/trials/watchdog-trial.sh              in a clone of this repository, with Go
#   docs/trials/watchdog-trial.sh <program>    with one that was built before:
#                                              CGO_ENABLED=0 go test -c -o <program> ./internal/agent/service
#
# It runs units of its own with a program that only talks to systemd. It never touches nodes-agent, its files, the network or Docker.
# Needed before the release: a mistake here ends the agent of every node again and again.
set -u
name=nodes-watchdog-trial
here=$(cd "$(dirname "$0")" && pwd)
repo=$here/../..
program=/usr/local/bin/$name
units=/run/systemd/system # gone after a restart of the machine, whatever happens here

[ "$(ps -p 1 -o comm=)" = systemd ] || { echo "this machine does not run systemd: nothing was done"; exit 2; }
work=$(mktemp -d) || exit 2
if [ $# -gt 0 ]; then
  cp -- "$1" "$work/program" || exit 2
else
  (cd "$repo" && CGO_ENABLED=0 go test -c -o "$work/program" ./internal/agent/service) || { echo "the program cannot be built: nothing was done"; exit 2; }
fi
sudo -v || { echo "this needs sudo: nothing was done"; exit 2; }
if [ -e "$program" ] || compgen -G "$units/$name-*" > /dev/null; then
  echo "another trial runs, or one was killed. Take it away first:"
  echo "  sudo systemctl stop '$name-*'; sudo rm -f $program $units/$name-*.service; sudo systemctl daemon-reload"
  rm -rf "$work"; exit 2
fi

cases="works silent before hangs swapped"
undo() {
  trap - EXIT INT TERM HUP
  for c in $cases; do
    sudo systemctl kill -s KILL "$name-$c" 2>/dev/null # one of them is stopped, and would take long to end
    sudo systemctl stop "$name-$c" 2>/dev/null
    sudo systemctl reset-failed "$name-$c" 2>/dev/null
    sudo rm -f "$units/$name-$c.service"
    sudo rm -rf "/var/lib/private/$name-$c" "/var/lib/$name-$c"
  done
  sudo rm -f "$program"
  sudo systemctl daemon-reload
  rm -rf "$work"
}
trap undo EXIT
trap 'exit 130' INT TERM HUP

show() { systemctl show "$1" -p "$2" --value; }
agent="$(show nodes-agent MainPID) $(show nodes-agent NRestarts)"

# The unit as it is released, with another program and names of its own.
unit() { # <case> <mode of the program>
  sed -e "s|^ExecStart=.*|ExecStart=$program -test.run ^TestTheProgramOfTheTrial\$ -test.timeout 0|" -e '/^ExecStartPre=/d' \
    -e "s|^StateDirectory=.*|StateDirectory=$name-$1|" -e "s|^RuntimeDirectory=.*|RuntimeDirectory=$name-$1|" \
    -e "s|^\[Service\]|[Service]\nEnvironment=NODES_WATCHDOG_TRIAL=$2|" "$repo/internal/agent/service/nodes-agent.service"
}
[ -f "$repo/internal/agent/service/nodes-agent.service" ] || { echo "the unit is not beside this script: run it in the repository"; exit 2; }
unit works works > "$work/works"
unit silent silent > "$work/silent"
unit before works | sed -e '/^NotifyAccess=/d' > "$work/before"
unit hangs once > "$work/hangs"
unit swapped once > "$work/swapped"

sudo install -m 0755 "$work/program" "$program" || exit 2
for c in $cases; do sudo install -m 0644 "$work/$c" "$units/$name-$c.service" || exit 2; done
sudo systemctl daemon-reload || exit 2
for c in $cases; do sudo systemctl start "$name-$c" || { echo "FAIL: systemd does not start $name-$c"; journalctl -n 20 --no-pager -u "$name-$c"; exit 1; }; done
echo "systemd $(systemctl --version | head -n 1). Five units run; the results come in two minutes."
sleep 15
watched=$(show "$name-works" WatchdogUSec)
sudo systemctl restart "$name-swapped" # now one that never speaks, as after a way back to a program of before
swapped=$(show "$name-swapped" MainPID)
hung=$(show "$name-hangs" MainPID)
[ "${hung:-0}" -gt 1 ] && sudo kill -STOP "$hung"
sleep 100

failed=0
check() { # <what> <true or false> <what was seen>
  if [ "$2" = true ]; then echo "PASS: $1"; else echo "FAIL: $1 ($3)"; failed=1; fi
}
is() { [ "$1" = "$2" ] && echo true || echo false; }
restarts() { echo "$(show "$name-$1" ActiveState) $(show "$name-$1" NRestarts)"; }
check "the program has turned the watchdog on" "$(is "$watched" 30s)" "WatchdogUSec=$watched"
check "an agent that works is left alone" "$(is "$(restarts works)" "active 0")" "$(restarts works)"
check "a program that never speaks is left alone in the new unit" "$(is "$(restarts silent)" "active 0")" "$(restarts silent)"
check "the new program is left alone in the unit of before" "$(is "$(restarts before)" "active 0")" "$(restarts before)"
check "one that hangs is ended and starts again, once" "$(is "$(restarts hangs)" "active 1")" "$(restarts hangs)"
check "after a change of the program nothing is left of the watchdog" "$(is "$(restarts swapped) $(show "$name-swapped" MainPID)" "active 0 $swapped")" "$(restarts swapped)"
now="$(show nodes-agent MainPID) $(show nodes-agent NRestarts)"
check "nodes-agent was not touched" "$(is "$now" "$agent")" "before $agent, now $now"
if [ $failed = 0 ]; then echo "RESULT: PASS"; else
  echo "RESULT: FAIL. The last lines of the units:"
  for c in $cases; do journalctl -n 8 --no-pager -u "$name-$c"; done
fi
exit $failed
