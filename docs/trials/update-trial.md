# The trials of the updates in a virtual machine

The agent updates itself (contract, section 12.1). The other tests only pretend a machine. These have a real kernel, systemd and Docker, good and bad agents, power cuts, and a control service that goes away.
**Run the cases of the table below before a release that changes the updater, its start line or a unit of the agent.** The gate of a release compiles and vets them (`go test -vet=all ./...`) and runs none: without
`NODES_UPDATE_TRIAL` the test is skipped.

| file | what it is |
|---|---|
| `docs/trials/update-build.sh` | makes the directory of the trials: QEMU, a disk with Docker, the agents, the program of the trial |
| `docs/trials/update-trial.sh` | runs cases, each on a new machine |
| `docs/trials/update-queue` | the cases that it runs when none is named, with their limits |
| `docs/trials/guest/` | what runs inside the machine: one program, and the network at its start |
| `internal/endtoend/update_*_test.go` | the control service, the power switch and the cases; all names are in `cases` in `update_cases_test.go` |

## What it needs

- An amd64 machine with Debian 12, as in the containers of the agents, with Go, Python, curl and `dpkg-deb`. No root and no `/dev/kvm`.
- **Memory:** one machine at a time, with 768 MiB. With QEMU and the control service that was at most 900 MiB. The build takes more, as any Go build.
- **Disk:** about 1.5 GB. Nothing of it is committed.
- **Time:** the machine is emulated, so a case takes 4 to 25 minutes, and the whole queue eight to nine hours. A host with other load makes it slower, and then a case can end as BROKEN.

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
docs/trials/update-trial.sh <directory> uninstall-loop:10-13   # only these rounds of uninstall-loop, about 12 minutes
setsid nohup docs/trials/update-trial.sh <directory> >> <directory>/run.log 2>&1 < /dev/null &   # the whole queue
touch <directory>/stop                                 # ends it after the case that runs now
```

Without a case it runs those of the queue that have no result for this commit yet, so it can be started again at any time. A case that needs a clone which was not given is left out, and the output says so.
The `real-*` cases use the door of the control service itself; all others play it, so that each case can say what it answers.

## Read the result

`<directory>/results.tsv` has a line for each case, `<directory>/cases/<case>.log` everything: the notes of the trial, the journal of the machine, and its console.

- **`PROOF:`** the case did what its name says, such as "the power is cut" or "the network ended by itself 6 times".
- **`MEASURED:`** a time or a number. It decides nothing by itself.
- **`KNOWN FAULT`** is one of the version before, in the cases `before-*`. They compare with it, and it does not make them fail.
- **`RESULT`** is one of these:

| result | meaning | what to do |
|---|---|---|
| `PASSED` | the agent did the right thing, and there is a proof | nothing |
| `RED` | the agent did not do what the case demands | read the log: it is a fault of the agent until the log shows otherwise |
| `REFUSED` | nothing was left or ran, but the agent refused a start that the case forced into a gap (`uninstall-loop`, rounds 12 and 13): "refused in the gap" | no pass by itself: read the times in the log, and let whoever approves the release decide |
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
