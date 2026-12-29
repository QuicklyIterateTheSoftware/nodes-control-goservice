set -u
H=${QITS_HOST_ROOT:-/proc/1/root}
S=${QITS_STAGE:-/state}
U=nodes-agent
B=$H/usr/local/bin/nodes-agent
F=$H/etc/systemd/system/$U.service
DU=nodes-agent-docker
D=$H/etc/systemd/system/$DU.service
K=$D.old
A=$D.absent
W=$B.swap
no() { echo "$1"; case "$2" in read|look) exit 0 ;; esac; exit 10; }
[ -f "$F" ] && [ -f "$B" ] || no absent "$1"
host() { nsenter -t 1 -m -u -i -n -p -- "$@"; }
if [ "$1" = install ] && [ "$(host systemctl is-active qits-node-tunnel-back.timer 2>/dev/null)" = active ]; then echo "the tunnel is paused"; exit 13; fi
if [ "$1" = use-off ]; then host /usr/local/bin/nodes-agent use off 2>&1 || exit 14; exit 0; fi
sum() { sha256sum "$1" | cut -d' ' -f1; }
running() {
  case "$(host systemctl is-active "$1" 2>/dev/null)" in
    active|activating|reloading|deactivating|failed) return 0 ;;
  esac
  return 1
}
running "$U" || no stopped "$1"
# half: the last update was cut off. A mark that names another program is of one that a person has replaced since.
half() { [ -f "$W" ] && grep -qF "$(sum "$B")" "$W"; }
case "$1" in read|look|install) if half; then no half "$1"; fi ;; esac
# state is the main PID of $U, how often systemd restarted it since the last start by hand, and the boot. It
# fails when systemd does not say the PID: only a 0 of its own means that there is no process.
state() {
  p=$(host systemctl show -p MainPID --value "$U") && n=$(host systemctl show -p NRestarts --value "$U") || p=
  case "$p" in ''|*[!0-9]*) echo "systemd does not say how $U runs" >&2; return 1 ;; esac
  i=$(cat /proc/sys/kernel/random/boot_id 2>/dev/null)
  echo "$p ${n:--} ${i:--}"
}
if [ "$1" = look ]; then r=$(state) || exit 13; echo "$(sum "$B") $r"; exit 0; fi
if [ "$1" = read ]; then
  b=$(tr -cs 'a-z0-9:-' '\n' < "$B" | grep -Eo 'nodes-agent-build:[0-9a-f]{64}' | head -n 1 | cut -d: -f2)
  echo "$(sum "$B") ${b:--}"; exit 0
fi
# up restarts the unit $1, and says whether it stays up.
up() {
  host systemctl daemon-reload || return 1
  host systemctl reset-failed "$1" 2>/dev/null
  host systemctl restart "$1" || return 1
  [ "$1" != "$U" ] || first=$(state)
  sleep 3; a=$(host systemctl show -p MainPID --value "$1")
  sleep 7; b=$(host systemctl show -p MainPID --value "$1")
  [ "$(host systemctl is-active "$1")" = active ] && [ -n "$a" ] && [ "$a" != 0 ] && [ "$a" = "$b" ]
}
# dback puts the unit for containers back as $K or $A beside it say, and forgets them; $1 is 1 when it is to be
# restarted, 0 when not, "" when it is while it runs. It fails when the unit could not be put back.
dback() {
  if [ -f "$K" ]; then
    cp -p "$K" "$D" && host systemctl daemon-reload || return 1
    r=$1
    if [ -z "$r" ]; then
      if running "$DU"; then r=1; else r=0; fi
    fi
    [ "$r" = 0 ] || host systemctl restart "$DU" || return 1
  elif [ -f "$A" ]; then
    if [ -e "$D" ]; then
      host systemctl disable --now "$DU" && rm -f "$D" && host systemctl daemon-reload || return 1
    fi
  fi
  rm -f "$K" "$A"
}
clean() { rm -f "$B.new" "$F.new"; }
# back ends the helper: $1 is what went wrong, $2 the exit when the old one is back and up, $3 what it says then.
back() {
  if [ -f "$F.old" ] && ! mv -f "$F.old" "$F"; then
    rm -f "$W"
    echo "$1, and the old program could not be put back: the new one is still installed"; exit 22
  fi
  if [ -f "$B.old" ] && ! mv -f "$B.old" "$B"; then
    up "$U" # the new program with the old unit, which it can run with
    dback "" || echo "the unit for containers could not be put back"
    rm -f "$W"
    echo "$1, and the old program could not be put back: the new one is still installed, with the old unit"; exit 22
  fi
  if up "$U"; then s=$3 e=$2; else s="$1; the old program was put back and does not stay up either" e=21; fi
  dback "" || s="$s; the unit for containers could not be put back"
  rm -f "$W"
  echo "$s"; exit "$e"
}
if [ "$1" = mend ]; then
  half || { echo "nothing to mend"; exit 10; }
  clean
  back "the update was cut off" 0 mended
fi
if [ "$1" = restore ]; then
  [ "$(sum "$B")" = "$2" ] || { echo "the installed program is not $2 any more"; exit 10; }
  [ -f "$B.old" ] && [ -f "$F.old" ] || { echo "the old program is not kept"; exit 11; }
  echo "$2 $(sum "$B.old")" > "$W" || rm -f "$W" # without space for the mark it goes on
  back "the new agent did not work" 0 restored
fi
[ "$1" = install ] || { echo "unknown mode $1"; exit 2; }
[ "$(sum "$B")" = "$3" ] || { echo "the installed program is not $3 any more"; exit 10; }
# What an earlier install kept of the unit for containers is not this one's.
rm -f "$K" "$A" || { echo "could not forget the unit for containers of an earlier update"; exit 11; }
cp "$S/nodes-agent/nodes-agent" "$B.new" && chmod 0755 "$B.new" || { clean; echo "could not stage $B.new"; exit 11; }
[ "$(sum "$B.new")" = "$2" ] || { clean; echo "the staged program is not $2"; exit 11; }
if ! host /usr/local/bin/nodes-agent.new unit > "$F.new" 2>/dev/null \
  || ! grep -qx 'ExecStart=/usr/local/bin/nodes-agent run' "$F.new"; then
  clean; echo "the new program does not start on this machine, or its unit could not be written"; exit 12
fi
chmod 0644 "$F.new" && cp -p "$B" "$B.old" && cp -p "$F" "$F.old" || { clean; rm -f "$B.old" "$F.old"; echo "could not keep the old program"; exit 11; }
echo "$2 $3" > "$W" || { clean; rm -f "$B.old" "$F.old" "$W"; echo "could not mark the update"; exit 11; }
mv -f "$B.new" "$B" || { clean; rm -f "$B.old" "$F.old" "$W"; echo "could not swap the program"; exit 11; }
if ! mv -f "$F.new" "$F"; then # nothing was restarted yet
  clean
  if mv -f "$B.old" "$B"; then rm -f "$F.old" "$W"; echo "could not swap the unit"; exit 11; fi
  rm -f "$W"
  echo "could not swap the unit, and the old program could not be put back: the new one is still installed"; exit 22
fi
up "$U" || back "the new agent did not stay up" 20 "rolled back"
rm -f "$W"
echo "started $first"
# The service for containers: the same program, its own unit. The new agent stays, whatever becomes of it.
if ! host /usr/local/bin/nodes-agent unit docker > "$D.new" 2>/dev/null \
  || ! grep -qx 'ExecStart=/usr/local/bin/nodes-agent docker' "$D.new"; then
  rm -f "$D.new"; echo updated; exit 0
fi
if [ -f "$D" ]; then
  if running "$DU"; then w=1; else w=0; fi # 0: a person stopped it
  cp -p "$D" "$K" && rm -f "$A" || k=no
else
  w=1
  : > "$A" && rm -f "$K" || k=no
fi
if [ "${k:-}" = no ]; then
  rm -f "$D.new" "$K" "$A"
  echo "updated; the service for containers did not get its new unit, as its old one could not be kept"; exit 23
fi
why="could not be installed"
if chmod 0644 "$D.new" && mv -f "$D.new" "$D" && host systemctl daemon-reload; then
  [ "$w" = 0 ] && { echo updated; exit 0; }
  if [ -f "$A" ] && ! host systemctl enable "$DU"; then
    :
  elif up "$DU"; then
    echo updated; exit 0
  else
    why="did not stay up"
  fi
fi
rm -f "$D.new"
if [ -f "$A" ]; then did="was taken off" didnot="could not be taken off"; else did="was put back" didnot="could not be put back"; fi
if dback "$w"; then
  echo "updated; the service for containers $why and $did"
else
  echo "updated; the service for containers $why, and $didnot"
fi
exit 23
