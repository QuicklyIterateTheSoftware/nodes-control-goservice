#!/usr/bin/env python3
"""The results of a round as Markdown, for a comment: docs/trials/update-results.py <directory> [<machines>]
With --first: whether the first cases allow the long round (update-first.sh); it says why not, and ends with 1.

  docs/trials/update-results.py <directory> 3 | jq -Rs '{body: .}' | qits work comment create --entity=<item>"""
import os, re, sys

FIRST = ("crash-loop-fails-in crash-loop-slow-calls crash-loop-slow-stop crash-loop-killed-ok crash-loop-fails retry-disable-in "
         "crash-loop-slow-stop-10 crash-loop-fails-in-ok crash-loop-killed crash-loop-person crash-loop-after").split()
SLOW = "crash-loop-slow-stop"
args = [a for a in sys.argv[1:] if a != "--first"]
if not args:
    sys.exit(__doc__)
d = args[0]
read = lambda p: open(os.path.join(d, p), errors="replace").read()
commit, what = read("programs/commit").strip(), read("programs/what").strip()
is_ = {}
if os.path.exists(os.path.join(d, "results.tsv")):
    for line in read("results.tsv").splitlines()[1:]:
        f = (line.split("\t") + [""] * 7)[:7]
        if f[2] == commit:
            is_[f[1]] = f  # the last one of a case counts


def log(name):
    try:
        return read(f"cases/{name}.log")
    except OSError:
        return ""


def stop():  # how long the stop of a helper in its try took
    m = re.search(r"the stop of the old helper began .* and took ([0-9.]+) s", log("crash-loop-fails-in"))
    return float(m[1]) if m else None


def known():  # the known limit: only the updater is late, the network was in time, and the next start brings the updater
    f = is_.get(SLOW)
    return bool(f) and f[3] == "RED" and "STOP LONGER THAN THE LIMIT" in f[6] and len(re.findall(r"update_[a-z]+_test\.go:\d+:", f[6])) == 1 \
        and "PROOF: the next start of the network brought the updater" in log(SLOW)


if "--first" in sys.argv:
    why = [f"{n} is {is_[n][3] if n in is_ else 'without a result'}" for n in FIRST if not (n in is_ and is_[n][3] == "PASSED") and not (n == SLOW and known())]
    if stop() is None:
        why.append("the real stop of a helper in its try was not measured")
    elif stop() >= 10:
        why.append(f"the real stop of a helper in its try took {stop()} s")
    print("; ".join(why) or "the first cases allow the round")
    sys.exit(1 if why else 0)

queue = [l.split() for l in open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "update-queue")) if l.strip() and l[0] != "#"]
machines = int(args[1]) if len(args) > 1 else 1
script, before = os.path.exists(os.path.join(d, "seed/runner.sh")), os.path.exists(os.path.join(d, "before"))
left, out, beside, alone = [], [], 0, 0
for q in queue:
    if q[0] in is_:
        continue
    if re.match("(today|old|next|runner)-", q[0]) and not script or re.match("(before|live)-", q[0]) and not before:
        out.append(q[0])
        continue
    left.append(q[0])
    if q[3] == "beside":
        beside += int(q[2])
    else:
        alone += int(q[2])
print(f"**{what}**, {len(is_)} cases have a result, {len(left)} are left (about {beside // machines + alone} minutes with {machines} machines).\n")
print("| Case | Result | Seconds | Why |\n|---|---|---|---|")
for n, f in is_.items():
    print(f"| `{n}` | {f[3]}{' (known limit)' if n == SLOW and known() else ''} | {f[4]} | {f[6].strip().replace('|', '/')[:300]} |")
if stop() is not None:
    print(f"\nThe real stop of a helper in its try took {stop()} s.")
if left:
    print("\nLeft: " + ", ".join(left) + ".")
if out:
    print("\nLeft out, as their programs were not given to the build: " + ", ".join(out) + ".")
