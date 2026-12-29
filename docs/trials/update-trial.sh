#!/bin/bash
# The updates of the agent by itself (docs/contract.md, 12.1) on a real machine, which is virtual: with a kernel, a systemd and a Docker of its own, good and
# bad agents, power cuts, and a control service that goes away. docs/trials/update-trial.md says how to run it and how to read it.
#
#   docs/trials/update-build.sh <directory>             first, and after each change of the clone
#   docs/trials/update-trial.sh <directory>             the cases of update-queue that have no result for this commit yet
#   docs/trials/update-trial.sh <directory> <case> ...  these cases, also when they have one
#   docs/trials/update-trial.sh <directory> uninstall-loop:10-13   only these rounds of it; the result has that name, so it does not count for the whole case
#
# Each case gets a new machine of 768 MiB, one after the other. The results are in <directory>/results.tsv and <directory>/cases/<case>.log. `touch
# <directory>/stop` ends it after the case that runs now; started again, it goes on with the next one.
#
#   QUEUE=<file>       another list than update-queue. It is read anew before each case, so it may be changed meanwhile
#   MOST_MEMORY=<MiB>  a case begins only while the container around it uses less than this
set -u
[ $# -ge 1 ] || { echo "usage: $0 <directory> [<case> ...]"; exit 2; }
repo=$(cd "$(dirname "$0")/../.." && pwd)
dir=$(cd "$1" 2>/dev/null && pwd) && commit=$(cat "$dir/programs/commit" 2>/dev/null) && [ -e "$dir/prepared.qcow2" ] || { echo "run docs/trials/update-build.sh $1 first"; exit 2; }
shift
queue=${QUEUE:-$repo/docs/trials/update-queue}
[ -r "$queue" ] || { echo "no file $queue"; exit 2; }
exec 9> "$dir/lock"
flock -n 9 || { echo "a trial runs in $dir already"; exit 2; }
results=$dir/results.tsv
libraries=$dir/qemu/usr/lib/x86_64-linux-gnu:$dir/qemu/lib/x86_64-linux-gnu
export TMPDIR=$dir/tmp # it gives the trial a database of its own: pgtest shares one for each TMPDIR
mkdir -p "$dir/cases" "$TMPDIR"
rm -f "$dir/stop" # of a run before
[ -e "$results" ] || printf 'time\tcase\tcommit\tresult\tseconds\twhy\n' > "$results"

say() { echo "$(date -u +%FT%TZ) $*"; }
rest() { # ends what a case that was cut off has left
  pkill -KILL -f "file=$dir/disk.qcow2" 2>/dev/null
  pkill -KILL -f "^$dir/programs/trial " 2>/dev/null
  sleep 1
}
there() { grep -q "^$1 " "$dir/programs/list"; }
lacks() { # <case>: which variable of update-build.sh it needs and did not have
  case "$1" in
    before-* | live-*) there before || echo BEFORE ;;
    today-*) there today && [ -e "$dir/seed/runner.sh" ] || echo "TODAY and SCRIPT" ;;
    old-*) there old && [ -e "$dir/seed/runner.sh" ] || echo "OLD and SCRIPT" ;;
    next-*) there next && [ -e "$dir/seed/runner.sh" ] || echo "NEXT and SCRIPT" ;;
    runner-*) [ -e "$dir/seed/runner.sh" ] || echo SCRIPT ;;
  esac
}
limit() { awk -v name="$1" '$1 == name {print $2; found = 1; exit} END {if (!found) print 60}' "$queue"; }
left=
next() { # the first line of the queue without a result for this commit
  awk -v commit="$commit" -v left="$left" 'BEGIN { n = split(left, l, " "); for (i = 1; i <= n; i++) done[l[i]] = 1 }
    NR == FNR { split($0, f, "\t"); if (f[3] == commit) done[f[2]] = 1; next } NF && $1 !~ /^#/ && !($1 in done) { print $1; exit }' "$results" "$queue"
}

bad=0
one() { # <name>: a case, <case>#2 for the same once more, or uninstall-loop:<rounds>
  local name=$1 case=${1%%[#:]*} rounds= most log since pid code took now peak=0 result why=
  case "$name" in *:*) rounds=${name#*:} rounds=${rounds%%#*} ;; esac
  most=$(limit "$name")
  log=$dir/cases/$name.log
  rest
  while [ -n "${MOST_MEMORY:-}" ] && [ "$(awk '$1 == "anon" {print int($2 / 1048576)}' /sys/fs/cgroup/memory.stat)" -gt "$MOST_MEMORY" ]; do say "waits for memory"; sleep 30; done
  : > "$dir/console.txt"
  : > "$dir/notes.txt"
  rm -f "$dir/logs/$case.txt"
  LD_LIBRARY_PATH=$libraries "$dir/qemu/usr/bin/qemu-img" create -q -f qcow2 -F qcow2 -b "$dir/prepared.qcow2" "$dir/disk.qcow2" || exit 2
  say "$name begins, at most $most minutes; load $(cut -d' ' -f1-3 /proc/loadavg)"
  since=$(date +%s)
  echo "case $name, commit $commit, begun $(date -u +%FT%TZ), load of the host $(cut -d' ' -f1-3 /proc/loadavg)" > "$log"
  (cd "$repo/internal/endtoend" && XDG_CACHE_HOME=$dir/cache GOMEMLIMIT=100MiB NODES_UPDATE_TRIAL=$dir NODES_UPDATE_CASES=$case NODES_UPDATE_ROUNDS=$rounds exec timeout -k 20 "${most}m" \
    "$dir/programs/trial" -test.run '^TestTheUpdateTrial$' -test.v -test.timeout 0) >> "$log" 2>&1 < /dev/null 9>&- &
  pid=$!
  while kill -0 $pid 2>/dev/null; do
    now=$(ps -eo rss=,args= | awk -v d="$dir/" 'index($0, d "disk.qcow2") || index($2, d "programs/trial") == 1 {s += $1} END {print int(s / 1024)}')
    [ "$now" -gt $peak ] && peak=$now
    sleep 5
  done
  wait $pid
  code=$?
  rest
  took=$(($(date +%s) - since))
  if [ $code = 124 ] || [ $code = 137 ]; then result=BROKEN why="the time limit of $most minutes"
  elif grep -q "^ *--- PASS: TestTheUpdateTrial/$case " "$log"; then
    if grep -q 'REFUSED IN THE GAP' "$log"; then result=REFUSED why="refused in the gap: $(grep -o 'round [0-9]* .*REFUSED IN THE GAP' "$log" | cut -d' ' -f1,2 | tr '\n' ' ')- all else passed"
    elif grep -q 'PROOF: ' "$log"; then result=PASSED; else result=BROKEN why="it passed without a proof"; fi
  elif grep -q 'BROKEN: ' "$log"; then result=BROKEN why=$(grep -m1 -o 'BROKEN: .*' "$log" | cut -c9-300)
  elif grep -q "^ *--- FAIL: TestTheUpdateTrial/$case " "$log"; then
    # The errors have no time in front of them, the notes do.
    result=RED why=$(grep -E '^ +update_[a-z]+_test.go:[0-9]+: ' "$log" | grep -vE '_test.go:[0-9]+: [0-9]{2}:[0-9]{2}:[0-9]{2} ' | grep -v ' has failed, and the machine' | head -n 3 | sed 's/^ *//' | cut -c1-300 | tr '\n\t' '  ')
  else result=BROKEN why="the case was not reached (exit $code)"; fi
  { echo; echo "RESULT $result $why"; echo "peak of memory: $peak MiB"; echo; echo "==== inside the machine"; cat "$dir/logs/$case.txt" 2>/dev/null; echo; echo "==== the console, its end"; tail -n 150 "$dir/console.txt"; } >> "$log"
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$name" "$commit" "$result" "$took" "$why" >> "$results"
  say "$name $result after $took s, peak $peak MiB $why"
  [ $result = PASSED ] || bad=$((bad + 1))
}
stopped() {
  [ -e "$dir/stop" ] || return 1
  rm -f "$dir/stop"
  say "stopped by the file stop"
}

if [ $# -gt 0 ]; then
  for name in "$@"; do
    case "$name" in uninstall-loop:*) ;; *:*) echo "only uninstall-loop has rounds: $name"; exit 2 ;; esac
    needs=$(lacks "${name%%[#:]*}")
    [ -z "$needs" ] || { echo "$name needs $needs in update-build.sh"; exit 2; }
  done
  for name in "$@"; do
    ! stopped || break
    one "$name"
  done
else
  while name=$(next) && [ -n "$name" ]; do
    ! stopped || break
    needs=$(lacks "${name%%[#:]*}")
    if [ -n "$needs" ]; then
      say "$name is left out: it needs $needs in update-build.sh"
      left="$left $name"
      continue
    fi
    one "$name"
  done
  # Of the whole queue, with the results of the runs before. The last one of a case counts.
  bad=$(awk -v commit="$commit" 'NR == FNR { split($0, f, "\t"); if (f[3] == commit) is[f[2]] = f[4]; next } NF && $1 !~ /^#/ && is[$1] != "PASSED" { n++ } END { print n + 0 }' "$results" "$queue")
fi
[ $bad = 0 ] && echo "RESULT: PASS" || { echo "RESULT: FAIL, $bad cases have not passed: $results"; exit 1; }
