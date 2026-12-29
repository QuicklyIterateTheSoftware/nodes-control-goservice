#!/bin/bash
# The trials of nodes-99, nodes-101 and nodes-103 in virtual machines, one after the other, each on a new machine:
#   setsid nohup ./drive.sh >> drive.log 2>&1 < /dev/null &
# It takes the cases of `queue` in order, and leaves out those that have a line in results.tsv: so it can be started again at any time, and to run a case once
# more, take its line out of results.tsv, or add it to the queue as <case>#2. `touch stop` ends it after the case that runs now.
cd "$(dirname "$0")" || exit 2
exec 9> drive.lock; flock -n 9 || { echo "it runs already: $(cat drive.pid)"; exit 1; }
echo $$ > drive.pid
D=$PWD/dir; Q=$D/qemu; commit='771a1bd+6525eb7'; cases=$PWD/logs; mkdir -p "$cases"
say() { echo "$(date -u +%FT%TZ) $*"; }
rest() { pkill -KILL -f "file=$D/disk.qcow2" 2>/dev/null; pkill -KILL -f "^$D/programs/trial " 2>/dev/null; sleep 1; } # what a case that was cut off has left
# TMPDIR gives the trials a database of their own (pgtest shares one for each TMPDIR); the next case ends one that was left.
export TMPDIR=$D/tmp; mkdir -p "$TMPDIR"
[ -e results.tsv ] || printf 'time\tcase\tcommit\tresult\tseconds\tlog\n' > results.tsv
say "the drive begins, PID $$"
rm -f DONE
next() { awk 'NR == FNR { split($0, f, "\t"); done[f[2]] = 1; next } NF && $1 !~ /^#/ && !($1 in done) { print $1, $2; exit }' results.tsv queue; }
while read -r name limit < <(next) && [ -n "$name" ]; do # the queue is read anew each time, so it may be changed meanwhile
  [ -e stop ] && { say "stopped by the file stop"; exit 0; }
  case=${name%%#*}; log=$cases/$name.log
  rest
  while [ "$(awk '$1 == "anon" {print $2}' /sys/fs/cgroup/memory.stat)" -gt 7500000000 ]; do say "waits for memory"; sleep 30; done
  log=$cases/$name.log
  : > "$D/console.txt"; : > "$D/notes.txt"; rm -f "$D/logs/$case.txt"
  LD_LIBRARY_PATH=$Q/usr/lib/x86_64-linux-gnu:$Q/lib/x86_64-linux-gnu "$Q/usr/bin/qemu-img" create -q -f qcow2 -F qcow2 -b "$D/prepared.qcow2" "$D/disk.qcow2"
  say "$name begins, at most $limit minutes; load $(cut -d' ' -f1-3 /proc/loadavg)"
  since=$(date +%s)
  { echo "case $name, commit $commit, begun $(date -u +%FT%TZ), load of the host $(cut -d' ' -f1-3 /proc/loadavg)"; } > "$log"
  (cd src/internal/endtoend && XDG_CACHE_HOME=$D/cache GOMEMLIMIT=100MiB NODES_UPDATE_TRIAL=$D NODES_UPDATE_CASES=$case timeout -k 20 "${limit}m" \
    "$D/programs/trial" -test.run '^TestTheUpdateTrial$' -test.v -test.timeout 0) >> "$log" 2>&1 < /dev/null 9>&- &
  pid=$!; peak=0
  while kill -0 $pid 2>/dev/null; do
    now=$(ps -eo rss=,args= | awk -v d="$D/" 'index($0, d "disk.qcow2") || index($2, d "programs/trial") == 1 {s += $1} END {print int(s / 1024)}')
    [ "${now:-0}" -gt $peak ] && peak=$now
    sleep 5
  done
  wait $pid; code=$?
  rest
  took=$(($(date +%s) - since))
  if [ $code = 124 ] || [ $code = 137 ]; then result=BROKEN why="the time limit of $limit minutes"
  elif grep -q "^ *--- PASS: TestTheUpdateTrial/$case " "$log"; then
    if grep -q 'PROOF: ' "$log"; then result=PASSED why=; else result=BROKEN why="it passed without a proof"; fi
  elif grep -q 'BROKEN: ' "$log"; then result=BROKEN why=$(grep -m1 -o 'BROKEN: .*' "$log" | cut -c1-300)
  elif grep -q "^ *--- FAIL: TestTheUpdateTrial/$case " "$log"; then
    result=RED why=$(grep -E '^ +update_[a-z]+_test.go:[0-9]+: ' "$log" | grep -vE '_test.go:[0-9]+: [0-9]{2}:[0-9]{2}:[0-9]{2} ' | grep -v ' has failed, and the machine' | head -n 3 | cut -c1-300 | tr '\n' ' ')
  else result=BROKEN why="the case was not reached (exit $code)"; fi
  { echo; echo "RESULT $result $why"; echo "peak of memory: $peak MiB"; echo; echo "==== inside the machine"; cat "$D/logs/$case.txt" 2>/dev/null; echo; echo "==== the console, its end"; tail -n 150 "$D/console.txt"; } >> "$log"
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$name" "$commit" "$result" "$took" "$log" >> results.tsv
  [ $result = PASSED ] || printf '%s\t%s\t%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$name" "$result" "$why" "$log" >> ALARM
  say "$name $result after $took s, peak $peak MiB $why"
done
date -u +%FT%TZ > DONE
say "the drive is over"
