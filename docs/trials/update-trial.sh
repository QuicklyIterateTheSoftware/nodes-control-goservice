#!/bin/bash
# The updates of the agent by itself (docs/contract.md, 12.1) on a real machine, which is virtual: with a kernel, a systemd and a Docker of its own, good and
# bad agents, power cuts, and a control service that goes away. docs/trials/update-trial.md says how to run it and how to read it.
#
#   docs/trials/update-build.sh <directory>                             first, and after each change of the clone
#   docs/trials/update-trial.sh <directory> [-m <machines>]             the cases of update-queue that have no result for this commit yet
#   docs/trials/update-trial.sh <directory> [-m <machines>] <case> ...  these cases, also when they have one
#   docs/trials/update-trial.sh <directory> uninstall-loop:10-13        only these rounds of it; the result has that name, and does not count for the whole case
#
# Each case gets a new machine of 768 MiB. With -m as many run beside each other, each in a directory of its own, <directory>/machines/<n>; a case that is
# "alone" in update-queue, or not in it, runs while no other does, after the others. The results are in <directory>/results.tsv, which only this script writes, and
# <directory>/cases/<case>.log, and those that have not passed also in <directory>/ALARM. `touch <directory>/stop` ends it after the cases that run now; started again, it goes on with the next one.
#
#   QUEUE=<file>       another list than update-queue. It is read anew before each case, so it may be changed meanwhile
#   KEEP_FREE=<MiB>    memory of the container that is left to others: a machine starts only with 1200 MiB beside that. 2500 without it
#   MOST_LOAD=<load>   a machine starts only below this load: the number of processors without it. When none runs, it waits for that at most ten minutes
set -u
classify() { # <exit code> <case> <most minutes> <log> <console>: prints "<result>\t<why>"
  local code=$1 case=$2 most=$3 log=$4 console=$5 result why= crash=
  if [ "$code" = 124 ] || [ "$code" = 137 ]; then result=BROKEN why="the time limit of $most minutes"
  elif grep -q "^ *--- PASS: TestTheUpdateTrial/$case " "$log"; then
    if grep -q 'PROOF: ' "$log"; then result=PASSED; else result=BROKEN why="it passed without a proof"; fi
  elif grep -q 'BROKEN: ' "$log"; then result=BROKEN why=$(grep -m1 -o 'BROKEN: .*' "$log" | cut -c9-300)
  elif grep -q "^ *--- FAIL: TestTheUpdateTrial/$case " "$log"; then
    # The errors have no time in front of them, the notes do.
    result=RED why=$(grep -E '^ +update_[a-z]+_test.go:[0-9]+: ' "$log" | grep -vE '_test.go:[0-9]+: [0-9]{2}:[0-9]{2}:[0-9]{2} ' | grep -v ' has failed, and the machine' | head -n 3 | sed 's/^ *//' | cut -c1-300 | tr '\n\t' '  ')
  else result=BROKEN why="the case was not reached (exit $code)"; fi
  if [ "$result" != PASSED ] && crash=$(grep -a -m1 -E 'Oops|kernel BUG' "$console" 2>/dev/null); then
    result=BROKEN why=$(printf '%s' "$crash" | tr '\r\n\t' '   ' | sed 's/^ *//; s/ *$//' | cut -c1-300)
  fi
  printf '%s\t%s\n' "$result" "$why"
}
[ "${BASH_SOURCE[0]}" = "$0" ] || return 0
usage() { echo "usage: $0 <directory> [-m <machines>] [<case> ...]"; exit 2; }
[ $# -ge 1 ] || usage
repo=$(cd "$(dirname "$0")/../.." && pwd)
dir=$(cd "$1" 2>/dev/null && pwd) && commit=$(cat "$dir/programs/commit" 2>/dev/null) && [ -e "$dir/prepared.qcow2" ] || { echo "run docs/trials/update-build.sh $1 first"; exit 2; }
shift
machines=1
if [ "${1:-}" = -m ]; then
  machines=${2:-}
  [[ $machines =~ ^[1-9]$ ]] || usage
  shift 2
fi
queue=${QUEUE:-$repo/docs/trials/update-queue}
[ -r "$queue" ] || { echo "no file $queue"; exit 2; }
exec 9> "$dir/lock"
flock -n 9 || { echo "a trial runs in $dir already"; exit 2; }
results=$dir/results.tsv
libraries=$dir/qemu/usr/lib/x86_64-linux-gnu:$dir/qemu/lib/x86_64-linux-gnu
mkdir -p "$dir/cases" "$dir/machines"
rm -f "$dir/stop" # of a run before
[ -e "$results" ] || printf 'time\tcase\tcommit\tresult\tseconds\tmachines\twhy\n' > "$results"

say() { echo "$(date -u +%FT%TZ) $*"; }
rest() { # <directory of a machine>: ends what a case that was cut off has left
  pkill -KILL -f "^$1/programs/trial " 2>/dev/null # first: it could start the machine again
  pkill -KILL -f "file=$1/disk.qcow2" 2>/dev/null
  sleep 1
}
there() { grep -q "^$1 " "$dir/programs/list"; }
lacks() { # <name>: which variable of update-build.sh it needs and did not have
  case "$1" in
    before-* | live-*) there before || echo BEFORE ;;
    today-*) there today && [ -e "$dir/seed/runner.sh" ] || echo "TODAY and SCRIPT" ;;
    old-*) there old && [ -e "$dir/seed/runner.sh" ] || echo "OLD and SCRIPT" ;;
    next-*) there next && [ -e "$dir/seed/runner.sh" ] || echo "NEXT and SCRIPT" ;;
    runner-*) [ -e "$dir/seed/runner.sh" ] || echo SCRIPT ;;
  esac
}
word() { awk -v name="$1" -v n="$2" -v other="$3" '$1 == name {print $n == "" ? other : $n; found = 1; exit} END {if (!found) print other}' "$queue"; }
way() { [ "$(word "$1" 4 alone)" = beside ] && echo beside || echo alone; }

# one runs a case on a machine and writes its result into the directory of the machine; the loop below takes it from there.
one() { # <name> <machine> <how many run with it>: the name is a case, <case>#2 for the same once more, or uninstall-loop:<rounds>
  local name=$1 m=$dir/machines/$2 case=${1%%[#:]*} rounds= most log since pid code took now peak=0 result why=
  case "$name" in *:*) rounds=${name#*:} rounds=${rounds%%#*} ;; esac
  most=$(word "$name" 2 60)
  log=$dir/cases/$name.log
  rest "$m"
  mkdir -p "$m/tmp" "$m/logs"
  ln -sfn "$dir/qemu" "$m/qemu"
  ln -sfn "$dir/programs" "$m/programs"
  rm -rf "$m/seed" "$m/result" "$m/disk.qcow2"
  # The trial writes its certificate, its port and its tokens there, so each machine has its own; the programs are links.
  cp -rl "$dir/seed" "$m/seed" && rm -f "$m/seed/ca.pem" "$m/seed/port" "$m/seed"/token-* || return
  : > "$m/console.txt"
  : > "$m/notes.txt"
  rm -f "$m/logs/$case.txt"
  LD_LIBRARY_PATH=$libraries "$dir/qemu/usr/bin/qemu-img" create -q -f qcow2 -F qcow2 -b "$dir/prepared.qcow2" "$m/disk.qcow2" || return
  since=$(date +%s)
  echo "case $name, commit $commit ($(cat "$dir/programs/what" 2>/dev/null)), begun $(date -u +%FT%TZ) on machine $2, $3 at work, load of the host $(cut -d' ' -f1-3 /proc/loadavg)" > "$log"
  # TMPDIR gives the trial a database of its own: pgtest shares one for each TMPDIR. The ports are any that are free.
  (cd "$repo/internal/endtoend" && TMPDIR=$m/tmp XDG_CACHE_HOME=$dir/cache GOMEMLIMIT=100MiB NODES_UPDATE_TRIAL=$m NODES_UPDATE_CASES=$case NODES_UPDATE_ROUNDS=$rounds \
    exec timeout -k 20 "${most}m" "$m/programs/trial" -test.run '^TestTheUpdateTrial$' -test.v -test.timeout 0) >> "$log" 2>&1 < /dev/null &
  pid=$!
  while kill -0 $pid 2>/dev/null; do
    now=$(ps -eo rss=,args= | awk -v d="$m/" 'index($0, d "disk.qcow2") || index($2, d "programs/trial") == 1 {s += $1} END {print int(s / 1024)}')
    [ "$now" -gt $peak ] && peak=$now
    sleep 5
  done
  wait $pid
  code=$?
  rest "$m"
  took=$(($(date +%s) - since))
  IFS=$'\t' read -r result why < <(classify "$code" "$case" "$most" "$log" "$m/console.txt")
  { echo; echo "RESULT $result $why"; echo "peak of memory: $peak MiB"; echo; echo "==== inside the machine"; cat "$m/logs/$case.txt" 2>/dev/null; echo; echo "==== the console, its end"; tail -n 150 "$m/console.txt"; } >> "$log"
  printf '%s\t%s\t%s\t%s\n' "$result" "$took" "$peak" "$why" > "$m/result.new" && mv "$m/result.new" "$m/result"
}

declare -A pids=() names=() begun=() beside=()
bad=0 left= over= waits= solo= idle=$(date +%s)
end() { # the machines that run now, without a result
  local n
  for n in "${!pids[@]}"; do kill "${pids[$n]}" 2>/dev/null; done
  for n in "${!pids[@]}"; do
    wait "${pids[$n]}" 2>/dev/null
    rest "$dir/machines/$n"
    say "${names[$n]} is ended without a result"
  done
  pids=()
}
trap 'end; exit 130' INT TERM
collect() { # the results of the cases that are over
  local n name result took peak why
  for n in "${!pids[@]}"; do
    kill -0 "${pids[$n]}" 2>/dev/null && continue
    wait "${pids[$n]}" 2>/dev/null
    name=${names[$n]} result=BROKEN took=0 peak=0 why="the machine was not prepared"
    [ ! -s "$dir/machines/$n/result" ] || IFS=$'\t' read -r result took peak why < "$dir/machines/$n/result"
    unset "pids[$n]"
    idle=$(date +%s)
    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$name" "$commit" "$result" "$took" "${beside[$n]}" "$why" >> "$results"
    say "$name $result after $took s, peak $peak MiB $why"
    [ $result = PASSED ] || { bad=$((bad + 1)); printf '%s\t%s\t%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$name" "$result" "$why" "$dir/cases/$name.log" >> "$dir/ALARM"; }
    if [ $named = 0 ] && [ $result = RED ] && [ "$(word "$name" 5 -)" = ends ]; then
      say "$name ends the round"
      over=1
    fi
  done
  [ -z "$over" ] || end
}
room() { # whether one more machine may start. A young one does not show in the memory and the load yet
  local n now young=0 max used load
  now=$(date +%s)
  for n in "${!pids[@]}"; do [ $((now - ${begun[$n]})) -gt 120 ] || young=$((young + 1)); done
  max=$(awk '/^MemTotal/ {print int($2 / 1024)}' /proc/meminfo)
  used=$(awk '/^MemTotal/ {t = $2} /^MemAvailable/ {a = $2} END {print int((t - a) / 1024)}' /proc/meminfo)
  if [[ $(cat /sys/fs/cgroup/memory.max 2>/dev/null) =~ ^[0-9]+$ ]]; then
    max=$(($(cat /sys/fs/cgroup/memory.max) / 1048576))
    used=$(awk '$1 == "anon" {print int($2 / 1048576)}' /sys/fs/cgroup/memory.stat)
  fi
  if [ $((max - used - ${KEEP_FREE:-2500})) -lt $((1200 * (young + 1))) ]; then
    [ "$waits" = memory ] || say "waits for memory: $used of $max MiB are in use"
    waits=memory
    return 1
  fi
  load=$(cut -d' ' -f1 /proc/loadavg)
  if ! awk -v l="$load" -v y=$young -v m="${MOST_LOAD:-$(nproc)}" 'BEGIN {exit !(l + 2 * y < m)}' && { [ ${#pids[@]} -gt 0 ] || [ $((now - idle)) -lt 600 ]; }; then
    [ "$waits" = load ] || say "waits: the load is $load, and $young machines have just begun"
    waits=load
    return 1
  fi
  waits=
}
next() { # <way>: the first case of that way which has no result, does not run and is not left out
  local run="${left}" n
  for n in "${!pids[@]}"; do run="$run ${names[$n]}"; done
  if [ $named = 1 ]; then
    for n in "${todo[@]}"; do [ "$(way "$n")" = "$1" ] && { echo "$n"; return; }; done
    return
  fi
  awk -v commit="$commit" -v run="$run" -v way="$1" 'BEGIN { n = split(run, l, " "); for (i = 1; i <= n; i++) done[l[i]] = 1 }
    NR == FNR { split($0, f, "\t"); if (f[3] == commit) done[f[2]] = 1; next }
    NF && $1 !~ /^#/ && !($1 in done) && ($4 == "beside" ? "beside" : "alone") == way { print $1; exit }' "$results" "$queue"
}
begin() { # <name> <way>
  local n=1 i rest=()
  while [ -n "${pids[$n]:-}" ]; do n=$((n + 1)); done
  names[$n]=$1 begun[$n]=$(date +%s) beside[$n]=$((${#pids[@]} + 1))
  if [ $named = 1 ]; then
    for i in "${todo[@]}"; do [ "$i" = "$1" ] || rest+=("$i"); done
    todo=("${rest[@]}")
  fi
  say "$1 begins on machine $n, $2, at most $(word "$1" 2 60) minutes; ${#pids[@]} others run, load $(cut -d' ' -f1-3 /proc/loadavg)"
  one "$1" "$n" "${beside[$n]}" 9>&- &
  pids[$n]=$! solo=$2
}

named=0 todo=("$@")
if [ $# -gt 0 ]; then
  named=1
  [ -z "$(printf '%s\n' "$@" | sort | uniq -d)" ] || { echo "a case is named twice; the second one is <case>#2"; exit 2; }
  for name in "$@"; do
    case "$name" in uninstall-loop:*) ;; *:*) echo "only uninstall-loop has rounds: $name"; exit 2 ;; esac
    needs=$(lacks "$name")
    [ -z "$needs" ] || { echo "$name needs $needs in update-build.sh"; exit 2; }
  done
else
  while read -r name _ _ _ ends; do # started again after such a red
    [ "$ends" = ends ] && [ "$(awk -F'\t' -v c="$commit" -v n="$name" '$2 == n && $3 == c {r = $4} END {print r}' "$results")" = RED ] &&
      { echo "$name is RED for $commit, which has ended this round: $results"; exit 1; }
  done < "$queue"
fi
for m in "$dir"/machines/*/; do [ -d "$m" ] && rest "${m%/}"; done
say "$commit ($(cat "$dir/programs/what" 2>/dev/null)), at most $machines machines"
while :; do
  collect
  [ -z "$over" ] || break
  if [ -z "${stop:-}" ] && [ -e "$dir/stop" ]; then
    rm -f "$dir/stop"
    stop=1
    say "stopped by the file stop; ${#pids[@]} cases run to their end"
  fi
  how=beside name=
  if [ -z "${stop:-}" ]; then
    name=$(next beside)
    [ -n "$name" ] || { how=alone name=$(next alone); }
  fi
  if [ -z "$name" ]; then
    [ ${#pids[@]} -gt 0 ] || break
  elif [ $named = 0 ] && needs=$(lacks "$name") && [ -n "$needs" ]; then
    say "$name is left out: it needs $needs in update-build.sh"
    left="$left $name"
    continue
  elif { [ $how$solo = besidebeside ] && [ ${#pids[@]} -lt "$machines" ] || [ ${#pids[@]} = 0 ]; } && room; then
    begin "$name" $how
    continue
  fi
  sleep 5
done
if [ $named = 0 ]; then # of the whole queue, with the results of the runs before. The last one of a case counts
  bad=$(awk -v commit="$commit" 'NR == FNR { split($0, f, "\t"); if (f[3] == commit) is[f[2]] = f[4]; next } NF && $1 !~ /^#/ && is[$1] != "PASSED" { n++ } END { print n + 0 }' "$results" "$queue")
fi
[ $bad = 0 ] && [ ${#todo[@]} = 0 ] && echo "RESULT: PASS" || { echo "RESULT: FAIL, $((bad + ${#todo[@]})) cases have not passed: $results"; exit 1; }
