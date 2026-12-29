#!/bin/bash
# The first cases of the helper race, and then, only when they allow it (update-results.py --first), the long round.
#
#   setsid nohup docs/trials/update-first.sh <directory> <branch or commit> [<machines>] > <directory>.log 2>&1 < /dev/null &
#
# The variables are those of update-round.sh. NOTE_ON="<item> ..." posts each case that has not passed at once as a comment there, and the table after the
# first cases and at the end. Started again it goes on: the first cases that have a result are not run again.
set -u
[ $# = 2 ] || [ $# = 3 ] || { echo "usage: $0 <directory> <branch or commit> [<machines>]"; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$1" && dir=$(cd "$1" && pwd) || exit 2
machines=${3:-1}
post() { # the text is on stdin
  local text item
  text=$(cat)
  for item in ${NOTE_ON:-}; do
    printf '%s\n' "$text" | jq -Rs '{body: .}' | qits work comment create --entity="$item" > "$dir/posted" 2>&1 && grep -q '^comment.id' "$dir/posted" || { echo "NOT POSTED on $item: $(head -c 300 "$dir/posted")"; printf '%s\n' "$text"; }
  done
}
ONLY_BUILD=1 "$here/update-round.sh" "$dir" "$2" || { echo "The build for the round of the updates on $2 has failed; nothing has run." | post; exit 2; }
trial=$dir/fold/docs/trials
have=$(cat "$dir/programs/commit")
touch "$dir/ALARM"
seen=$(wc -l < "$dir/ALARM")
while sleep 20; do
  now=$(wc -l < "$dir/ALARM")
  [ "$now" -gt "$seen" ] || continue
  { echo "@worker-12 @desk the trials of the agent's update, $(cat "$dir/programs/what"): not passed"; echo; tail -n +$((seen + 1)) "$dir/ALARM" | head -n $((now - seen)) | cut -f1-4 | sed 's/^/- /; s/\t/ · /g'; } | post
  seen=$now
done &
watch=$!
trap 'kill $watch 2>/dev/null' EXIT
trap 'kill $run 2>/dev/null; wait $run; exit 130' INT TERM
todo=()
for c in $(sed -n '/^FIRST = /,/split()/p' "$trial/update-results.py" | grep -oE '(crash-loop|retry)[a-z0-9-]*'); do
  awk -F'\t' -v c="$c" -v h="$have" '$2 == c && $3 == h {f = 1} END {exit !f}' "$dir/results.tsv" 2>/dev/null || todo+=("$c")
done
if [ ${#todo[@]} -gt 0 ]; then
  "$trial/update-trial.sh" "$dir" -m "$machines" "${todo[@]}" & run=$!
  wait $run
fi
sleep 25 # the last alarm
why=$("$trial/update-results.py" --first "$dir")
if [ $? != 0 ]; then
  echo "NO ROUND: $why"
  { echo "@worker-12 @desk **the long round does not start:** $why"; echo; "$trial/update-results.py" "$dir" "$machines"; } | post
  exit 1
fi
echo "THE ROUND BEGINS"
{ echo "@worker-12 @desk the first cases allow it: **the long round runs** with $machines machines, since $(date -u +%H:%M) UTC."; echo; "$trial/update-results.py" "$dir" "$machines"; } | post
"$trial/update-trial.sh" "$dir" -m "$machines" & run=$!
wait $run
code=$?
sleep 25
{ echo "@worker-12 @desk the long round has ended (exit $code)."; echo; "$trial/update-results.py" "$dir" "$machines"; } | post
exit $code
