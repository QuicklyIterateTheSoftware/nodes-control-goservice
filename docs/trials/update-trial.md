# The trials of the updates in a virtual machine

The agent updates itself (contract, section 12.1). The other tests only pretend a machine. These have a real kernel, systemd and Docker, good and bad agents, power cuts, and a control service that goes away.
**Run the cases of the table below before a release that changes the updater, its start line or a unit of the agent.** The gate of a release compiles and vets them (`go test -vet=all ./...`) and runs none: without
`NODES_UPDATE_TRIAL` the test is skipped.

| file | what it is |
|---|---|
| `docs/trials/update-build.sh` | makes the directory of the trials: QEMU, a disk with Docker, the agents, the program of the trial |
| `docs/trials/update-trial.sh` | runs cases, each on a new machine, several beside each other with `-m` |
| `docs/trials/update-queue` | the cases that it runs when none is named, with their limits, and which run alone |
| `docs/trials/update-round.sh` | builds and runs the whole queue on the fold of a release request |
| `docs/trials/guest/` | what runs inside the machine: one program, and the network at its start |
| `internal/endtoend/update_*_test.go` | the control service, the power switch and the cases; all names are in `cases` in `update_cases_test.go` |

## What it needs

- An amd64 machine with Debian 12, as in the containers of the agents, with Go, Python, curl and `dpkg-deb`. No root and no `/dev/kvm`.
- **Memory:** a machine has 768 MiB. With QEMU and the control service that was at most 900 MiB, and the script counts 1200 for each. The build takes more, as any Go build.
- **Disk:** about 1.5 GB. Nothing of it is committed.
- **Time:** the machine is emulated, so a case takes 4 to 25 minutes, and the whole queue about eight hours with one machine and five to six with three, of which three and a half are the cases that run alone. A host with other load makes it slower, and then a case can end as BROKEN.

`update-build.sh` downloads QEMU, Docker and the image of Debian 13, about 400 MB, from `snapshot.debian.org` and `cloud.debian.org`. [vm-trial.sums](vm-trial.sums) has each address with its SHA-256, and a file with another one is refused.

## Build

```bash
docs/trials/update-build.sh <directory>
BEFORE=<clone of the live version> docs/trials/update-build.sh <directory>   # also for before-* and live-*
```

It takes some minutes, and the first time some more for the disk. **Build again after each change of the clone:** the trials run the programs of the last build, and the results name its commit (`-dirty` when something was not committed; commit first, as all such builds have the same name).
For another image, delete `<directory>/prepared.qcow2` first. `DOWNLOADS`, `QEMU`, and the clones for `today-*`, `old-*`, `next-*` and `runner-*` are in the head of the script.

## Run

```bash
docs/trials/update-trial.sh <directory> crash-loop     # one case
docs/trials/update-trial.sh <directory> uninstall-loop:10-13   # only these rounds of uninstall-loop, about 9 minutes
setsid nohup docs/trials/update-trial.sh <directory> >> <directory>/run.log 2>&1 < /dev/null &   # the whole queue
touch <directory>/stop                                 # ends it after the case that runs now
```

Without a case it runs those of the queue that have no result for this commit yet, so it can be started again at any time. A case that needs a clone which was not given is left out, and the output says so.
The `real-*` cases use the door of the control service itself; all others play it, so that each case can say what it answers.

## Several machines, and which cases run alone

`-m 3` runs up to three cases beside each other. Each machine has a directory (`<directory>/machines/<n>`) with its own disk, seed, database and console, and free ports; one process writes `results.tsv`. A machine starts only when the memory and the load allow it (`KEEP_FREE`, `MOST_LOAD`), at any number.
The fourth word of a line in `update-queue` says `beside` or `alone`. The cases beside each other come first, then those alone, one after the other. A case that is not in the queue runs alone. **These are alone, as the time that the machine gets decides their result:**

| cases | why |
|---|---|
| `slow-*`, `*-slow`, `before-slow-cpu` | they give the machine a part of the time, and measure against that |
| `cut-*`, `retry-cut*` | the power is cut at one moment, and the start after it has its own times |
| `lock-*` | the lock is held for a fixed time after the start of the machine: a slower start is after it |
| `start-boot-busy` | its load is the machine's own, and both processors are full |
| `start-boot-nocard` | the machine looks once, 25 s after the network runs, and ends |

The cases `crash-loop-fails-in*` and `crash-loop-killed*` start another program while the helper of the old one is in a try, or has been killed in it. The old try fails, or succeeds (`-ok`); the new program has to have a try of its own.
`crash-loop-after`: the old helper is ended between the new keeper and the unit. `crash-loop-slow-calls`: each call of `systemctl` and `systemd-run` that the agent makes takes 1 s more. `crash-loop-slow-stop`: the stop of the old helper takes 28 s, longer than the start line has; when it is red with "STOP LONGER THAN THE LIMIT", the network ran in time, but the updater did not come by itself. **This is a known limit:** when the stop of the old helper takes longer than the 15 s of `installLaunchTimeout`, the updater comes with the next start of the network. The case checks that it does; any other error in it is a fault. `crash-loop-slow-stop-10`: the stop takes 10 s, which is within the limit, so the updater has to come. `crash-loop-person`: a person installs the new program, with the lock, and the start line may not disturb that. That it does not disturb the updater, which has the lock while it exchanges the program, is shown by `good` and `bad-*`.

A case that is red only beside others belongs to them, too: run it by its name, without `-m`, before you believe a red.
A fifth word `ends` says that a red of this case ends the round at once: the machines that run are ended without a result. Every other red is noted, and the round goes on. That word counts only for the queue, not for named cases.

## A round on the fold of a release request

What the nodes get is the fold of the request, not one branch. This makes a clone of the fold, merges the trial of this clone into it, builds, and runs the queue:

```bash
WITH=<commit of the mend> BEFORE=<live version> docs/trials/update-round.sh <directory> rel/<request>/fold 3
```

It goes on only when nothing but the files of the trial differs from the fold, and no file of a package that the agent is built from; it prints the commit of the fold, and each log has it. Started again it goes on where it was. When the fold has moved on, it begins anew; name the commit instead of the branch to stay with it.

A round takes hours, so start it detached: `setsid nohup <the command above> > <directory>/run.log 2>&1 < /dev/null &`.

- **See a red at once:** `<directory>/ALARM` exists as soon as a case has not passed, with its reason and its log. The last line of `run.log` is `RESULT:` when all is over.
- **Stop it** after the cases that run now: `touch <directory>/stop`. **At once:** `pkill -TERM -f 'update-trial.sh <directory> '`, which also ends the machines, without a result.
- **When the request is folded anew:** the round stays on the commit that it was built from, and counts as long as the code of the agent is the same. This compares two folds, with all that the agent and its relay are built from, and needs a clone that has both commits; run it in the clone of the round, `<directory>/fold`, after `git fetch origin rel/<request>/fold`:

```bash
A=<fold of the round> B=<fold of now>; git diff --stat --exit-code $A $B -- go.mod go.sum cmd/nodes-agent cmd/nodes-relay internal/agent \
  $(go list -deps -f '{{with .Module}}{{if .Main}}{{$.Dir}}{{end}}{{end}}' ./cmd/nodes-agent ./cmd/nodes-relay) && echo THE SAME AGENT
```


## Read the result

In rounds 12 and 13 of `uninstall-loop` the network starts in the gap, **not the helper**: the lock keeps that out on purpose. They pass, as a start really fell into the gap and nothing was left.

`<directory>/results.tsv` has a line for each case, with how many machines ran when it began, `<directory>/cases/<case>.log` everything: the notes of the trial, the journal of the machine, and its console.

- **`PROOF:`** the case did what its name says, such as "the power is cut" or "the network ended by itself 6 times".
- **`MEASURED:`** a time or a number. It decides nothing by itself.
- **`KNOWN FAULT`** is one of the version before, in the cases `before-*`. They compare with it, and it does not make them fail.
- **`RESULT`** is one of these:

| result | meaning | what to do |
|---|---|---|
| `PASSED` | the agent did the right thing, and there is a proof | nothing |
| `RED` | the agent did not do what the case demands | read the log: it is a fault of the agent until the log shows otherwise |
| `BROKEN` | nothing is said of the agent: the machine did not start, the moment did not come, the time was over, or the proof is missing | run the case again; if it stays so, mend the case |

## Which cases for which change

`good`, `bad-ends`, `live-and-back` and `live-bad` belong to every change: a good and a bad update, and those from and to the live version (`BEFORE`).

| change | cases |
|---|---|
| the start line and its helper (`update --install`, `cmd/nodes-agent/update.go`) | `crash-*`, `before-crash-*`, `retry-*`, `slow-*`, `start-*`, `uninstall-loop`, `updater-*` |
| how the program is exchanged, proven and put back (`internal/agent/update`) | `bad-*`, `cut-*`, `service-away`, `disk-full-*`, `download-cut`, `trial-full`, `left-files`, `off-two-builds`, `docker-*` |
| the lock and the cleaning of files | `lock-*`, `left-files`, `cut-copied`, `cut-kept`, `retry-uninstall*` |
| `uninstall`, `disable`, and what else a person does | `uninstall`, `uninstall-loop`, `retry-uninstall*`, `retry-disable*`, `retry-stop`, `retry-replaced`, `disabled-in-proof`, `stopped-*`, `updater-off`, `updater-by-hand` |
| a unit of the agent | `rights`, `startline-*`, `start-boot*`, `cut-unit`, `cut-docker-unit`, `cut-program`, `cut-trial-unit`, `bad-updater-unit` |
| what the control service answers (section 12.2) | `real-good`, `real-bad`, `service-away` |
| the runner of qits-system, or a node from before the updater | `runner-installs`, `today-*`, `old-*`, `next-*` |

Name the cases with their full names: the scripts know no `*`.

## How long a case takes

In minutes, with 2 for the machine to start and join, without KVM. The third column of `update-queue` has the figure of each case there; those that had not run yet are estimates.

| cases | minutes |
|---|---|
| `rights`, `startline-*`, `updater-dead`, `updater-unit`, `updater-ends`, `cut-first-*`, `cut-repair-*` (not `-slow`), `cut-unit`, `cut-docker-unit`, `cut-downloaded` | 3 to 4 |
| `crash-loop`, `retry-*` (not `retry-stop`), `start-boot-*`, `start-run`, `good`, `crash-keeper`, `disabled-in-proof` | 4 to 7 |
| `bad-*`, `cut-*` of the exchange, the proof and the way back, `updater-off`, `updater-failed`, `real-*`, `disk-full-*`, `runner-installs` | 5 to 10 |
| `crash-loop-fails`, `slow-restart`, `slow-boot`, `lock-*`, `docker-*`, `old-*`, `next-and-back`, `live-bad` | 8 to 12 |
| `today-and-back`, `service-away`, `retry-stop`, `slow-boot-cpu*`, `before-slow-cpu`, `left-files`, `*-slow` | 9 to 18 |
| `live-and-back`, `uninstall-loop` | 22 to 25 |

## Not tried

SELinux, arm64, and the kernels of the real nodes.

## The first cases, and then the round by itself

`update-first.sh <directory> <branch or commit> [<machines>]` builds as `update-round.sh` does, runs the cases of the helper race, and starts the whole queue only when they allow it: each has passed with its proof, the real stop of a helper in its try took less than 10 s, and `crash-loop-slow-stop` has passed or shows only the known limit. With `NOTE_ON="<item>"` it posts each case that has not passed, and the tables. `update-results.py <directory> <machines>` prints the table of what is there and what is left, as Markdown.
