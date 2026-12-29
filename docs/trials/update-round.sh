#!/bin/bash
# The whole round of update-queue on the code that a release request is going to release: its fold, with the files of the trial of this clone on top.
#
#   docs/trials/update-round.sh <directory> <branch or commit> [<machines>]        such as rel/ncons-rr-91/fold, and 3 machines; 1 without a number
#
# It makes a clone of the fold in <directory>/fold, merges the trial of this clone into it, and goes on only when nothing but the trial differs: no file that the
# agent is built from. Then it runs update-build.sh and update-trial.sh. Started again with the same code it goes on where it was; the fold with another commit
# is other code, and begins anew. A commit instead of the branch stays the same when the fold moves on.
#
#   WITH=<commit> ...     commits that have to be in it, such as a mend: without them it does not begin
#   BEFORE=<tag>          the version that is live, for before-* and live-*; without it these cases are left out
#   BUILD_WITH=<command>  stands before the build, such as `flock -o /tmp/heavy.lock`
#   ONLY_BUILD=1          ends after the build
#   DOWNLOADS, QEMU       as in update-build.sh; KEEP_FREE, MOST_LOAD as in update-trial.sh
set -u
[ $# = 2 ] || [ $# = 3 ] || { echo "usage: $0 <directory> <branch or commit> [<machines>]"; exit 2; }
repo=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p "$1" && dir=$(cd "$1" && pwd) || exit 2
ref=$2 machines=${3:-1} clone=$dir/fold
fail() { echo "$*"; exit 2; }
exec 8> "$dir/round"
flock -n 8 || fail "a round runs in $dir already"
[ -z "$(git -C "$repo" status --porcelain)" ] || fail "commit first: the trial of $repo is taken from its last commit"
[ -d "$clone/.git" ] || git clone -q --no-checkout "$repo" "$clone" || exit 2
git -C "$clone" remote set-url origin "$(git -C "$repo" remote get-url origin)"
cd "$clone" || exit 2
if ! [[ $ref =~ ^[0-9a-f]{40}$ ]] || ! git cat-file -e "$ref^{commit}" 2>/dev/null; then
  git fetch -q origin "$ref" || fail "there is no $ref"
  code=$(git rev-parse FETCH_HEAD)
else
  code=$ref
fi
git fetch -q "$repo" HEAD && trial=$(git rev-parse FETCH_HEAD) || exit 2
for c in ${WITH:-}; do
  git merge-base --is-ancestor "$c" "$code" 2>/dev/null || fail "$c is not in $ref ($code)"
done
git checkout -q --force --detach "$code" && git clean -qfdx || exit 2
# The same two commits always give the same commit, so that the results of a round that was stopped count.
when=$(git log -1 --format=%cI "$code")
GIT_AUTHOR_DATE=$when GIT_COMMITTER_DATE=$when git -c user.name=trial -c user.email=trial@localhost -c commit.gpgsign=false merge -q --no-ff \
  -m "code ${code:0:12} with the trial ${trial:0:12}" "$trial" || fail "the trial cannot be merged into $ref"

# Nothing but the trial may differ from the fold. The second look does not depend on names: what the agent and its relay are built from.
other=$(git diff --name-only "$code" HEAD | grep -vE '^(README\.md|docs/.*|internal/endtoend/update_[a-z]+_test\.go|internal/endtoend/testdata/gap/[a-z0-9-]+\.txt|internal/testkit/testkit\.go)$')
[ -z "$other" ] || fail "the trial changes more than itself: $other"
built=$(go list -deps -f '{{with .Module}}{{if .Main}}{{$.Dir}}{{end}}{{end}}' ./cmd/nodes-agent ./cmd/nodes-relay) && [ -n "$built" ] || exit 2
other=$(git diff --name-only "$code" HEAD -- go.mod go.sum $built)
[ -z "$other" ] || fail "the agent is not that of the fold: $other"
[ -z "$(git status --porcelain)" ] || fail "$clone is not clean"
echo "THE AGENT EQUALS $ref ($code): $(echo "$built" | wc -l) packages, go.mod and go.sum; the trial is $trial"

if [ -n "${BEFORE:-}" ]; then
  git fetch -q origin "refs/tags/$BEFORE" && live=$(git rev-parse 'FETCH_HEAD^{commit}') || fail "there is no version $BEFORE"
  rm -rf "$dir/before" && mkdir -p "$dir/before" && git archive "$live" | tar -x -C "$dir/before" || exit 2
  echo "BEFORE is $BEFORE ($live)"
  export BEFORE=$dir/before
fi
${BUILD_WITH:-} docs/trials/update-build.sh "$dir" || exit 2
[ -z "${ONLY_BUILD:-}" ] || exit 0
exec docs/trials/update-trial.sh "$dir" -m "$machines"
