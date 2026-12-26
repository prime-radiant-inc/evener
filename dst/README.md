# Crash simulator

`dst` runs the real hub, the real session daemons and the real web and iPhone
clients together on one simulated machine. One seed decides everything:
the plan, the order in which goroutines run, the clock, the network, the disk
and the faults. The same seed gives the same run, byte for byte, so a failure
found once can be replayed, filmed and cut down.

A seed means something only together with the build and with `-clients`: what a
seed draws changes with every feature, weight and kind of client that is added or
taken out. The number of a seed from an older build names another run. What has to
last is kept as a plan (`-draw` prints the plan of a seed), which stays the same.

At the end of a run everything is repaired, the installation settles, and what
every client shows is compared with a client that has never been used, with the
files on disk, and with what the plan sent and the model answered. Nothing may
be lost, repeated, out of order, stuck, or shown differently in two places.

## Run it

Linux only. The simulator needs root (or `CAP_SYS_ADMIN`), because every run gets a
disk in memory that it mounts for itself alone. Start it in the root of a checkout
with the JavaScript packages of `cmd/evener-hub/frontend` installed.

```bash
go run ./dst/cmd/dstbuild -o /tmp/dst ./cmd/evener   # first build: some minutes
/tmp/dst -clients web -seed 1 -n 100 -j 2            # seeds 1 to 100
/tmp/dst -clients web -seed 87 -v                    # one seed, with every event
/tmp/dst -clients web -seed 87 -shrink               # the fewest steps that still fail
/tmp/dst -plan plan.json -film run.json              # one plan, filmed for the page
```

The `ios` client is the Swift code of the iPhone app, built for Linux once:

```bash
dst/clients/ios/toolchain.sh                         # fetches Swift into /opt/swift-root
dst/clients/ios/build.sh
/tmp/dst -clients ios,web -seed 1 -n 100 -j 2
```

The web client is bundled on first use, and again whenever a file of the bundle has
changed (`DST_REBUILD=1` forces it). After a change to the iPhone code, run
`build.sh` again: a host that was built from other sources refuses to start.

The last line counts the runs, those with problems, and those in which the model never
finished an answer. Such a run has tried next to nothing: many of them mean that plans
do not get as far as they should.

Useful flags: `-twice` (run each plan again at other memory addresses and report a
difference; not with `-shrink`, which looks at one run), `-plan DIR` (every plan in a directory; with `-clients web`, those that need no
other client, and it says how many it left out), `-features a,b` (exactly these
features), `-want REGEX` (with `-shrink`: the problem to keep), `-keep` (copy the disk to
`ROOT/kept`; client wire logs are in `kept/log/<client>.jsonl`, what each client showed at the
end in `kept/log/<client>.screen<chat>.json`, daemon logs in
`kept/home/.local/state/evener/run/logs`), `-show` (what each client shows at the
end), `-results FILE` (one JSON line per run), `-limit 60s`, `-root DIR` (a
directory of its own for each simulator that runs at the same time), `-with a,b` (these
features in every generated plan, besides what the seed chooses; `-with eyes` has somebody
look at every client all along, which no seed chooses by itself), `-cpuprofile FILE` or
`DIR` (a profile of the run, or one per run; a profiled run takes another course).

A result line says what the run cost: `cpu_ms` is the processor time of the
simulator, and `phases` splits it and that of the client hosts into `start`, `plan`,
`settle` and `check`. Nothing is freed during a run. About one in a hundred needs more
than 1.5 GB; on one machine such runs take turns, whichever simulator they belong to, so
that `-j 4` fits into 16 GB. `full` marks a run that was ended because it took more than
6 GB (`-memory MB`, or the variable `DST_MEMORY`); where that happens depends on the
machine, so such a run does not repeat exactly.

### Very many runs

`-sum FILE` adds the runs up in one small file: how many there were, what they cost,
how often each device, feature, step (`kill hub`, `send web`) and known case occurred,
and every way to fail with its seeds and one example. Failures that differ only in
numbers, names and texts count as the same. The file also says which seeds are done:
started again with the same flags, the simulator goes on with the missing ones. It is
saved every 20 seconds, which is the most that an interruption can cost.

`-shard I/N` takes the I-th of N equal parts of the seeds, so that many machines can
share a range. `dsttally` adds their files up:

```bash
/tmp/dst -clients ios,web -seed 1 -n 1000000 -shard 7/50 -j 4 -q -limit 5h -sum shard-7.json
go run ./dst/cmd/dsttally -seeds 1-1000000 -o all.json shard-*.json
```

It prints the runs and failures by clients, the failures by kind, every way to fail
with its first seeds, and which of the wanted seeds are missing. `-seeds` of the
simulator takes the missing ones as they are printed, so a search can go on later and
elsewhere. A file that counts a seed for the second time, or whose counts do not match
its seeds, is named and left out whole, and the exit status is 1. Totals can be added up
again.

Runs of another commit, of other clients, with another `-memory` or with other flags
that change a run are kept apart, and `-shift` and the profiles are refused.
The client hosts read their code from the checkout when they start, so a tally also
holds a hash of it: if the sources have changed since, `-sum` refuses to go on.
Build from a clean checkout: changes that are not committed have no name, so `-sum`
refuses them. The
exit status of the simulator is 1 if any run had a problem and 2 if it could not go on.
Few long shards cost less than many short ones, because a client host takes about 5
seconds of processor time to get up to speed. `-results` still writes every run, about
5 KB each.

The workflow `Crash simulator campaign` does this on GitHub's runners. It starts only by
hand (Actions, Run workflow), builds once, runs the shards and adds them up; the summary
of the run shows the total, and the artifact `crash-sim-campaign-<run>` holds it. Runs
that fail do not fail the workflow. To go on another evening, start it again with the same
commit and clients and with the `missing` seeds in `seeds`, then add up the totals of all
evenings:

```bash
gh run download <run> -n crash-sim-campaign-<run>
go run ./dst/cmd/dsttally -seeds 1-10000000 -o all.json campaign-*.json
```

`dst/cmd/dstbuild -undo fix.patch` builds the program with one past fix taken out
again. When the fix is in client code, the program needs the changed sources under `-work`:
it bundles its clients from them, and does not start once another build has replaced them. `dst/cmd/dstrecall` does that for a directory of past fixes and counts how
many the simulator notices. `dst/recall` holds 37 of them, each as the patch that
takes the fix out of the present code. The patch is all a case has: what the fix was
for, and how to provoke it, stays out, because the simulator must find it by itself. A
change to the code around such a fix changes the patch with it; one that no longer
applies is reported as not built, and `dstrecall` ends with an error.

A run that the simulator itself broke off (`harness`, such as too much memory, or a failure of its own)
is no evidence, whatever it reported before: neither with the fix undone, nor when the current code is to
confirm it. `dstrecall` counts such seeds apart, as `cut_off`. An endless loop of the program (`spin`) and a
program that does not come up (`start`) end a run too, but they are findings. `doubtful_seeds` names the
seeds that the current code fails as well, now or with other interleavings: look at them as at any other
finding. `notes` says when a case could not be built with marks, or when `-clients` left the iPhone out and
its part of the patch in place.

For a missed case, `dstrecall` also says whether the simulator got there at all. The
program it searches counts how often each place ran that the patch changes; that
changes nothing about a run. The line of the case lists them under `marks`:

- `runs` is 0 at every place: no seed gets there. A kind of work, a fault or a wait is missing.
- The place ran, but a `… holds` place, which counts when a changed or removed condition
  is true, did not: the simulator gets there, but never in the state that matters.
- That ran as well: the wrong thing happened, or something else has to come with it, and
  no check noticed. Replay `seed`, the first one that came by, with `-v`.

"around it" stands at the nearest statement that can be counted when the change is inside
one; it can run without the changed part. What changes outside of functions has no mark, and neither has
Swift. `dstbuild -undo fix.patch -marks -work DIR` builds the same program by hand and writes the
places to `DIR/marks.json`; `-results` then has their counts under `hits`, by position in that list.

`dst/plans` holds the plans of defects that are fixed. `make crash-sim-plans` replays
them, and CI does so on pull requests; every one must end without a problem. When a
defect is fixed, add its plan here, with times or named moments (`when` with a `file`),
or with the kind of `line` that a write holds, instead of counted disk writes, so that it
still means the same after the code has changed. A plan also fails when one of its steps came to nothing: a fault
that struck nobody, a click on what was not there, a moment that never came (see below). Only a plan that a seed has drawn (`"drawn": true`, as
in the results and after `-shrink`) may have such steps: a run lists them beside its problems. Take them and that mark out
of a plan that you keep here. For the runner every
step has come to nothing until its code says otherwise, with `r.step.did`, `r.perform` or `r.due`. `dst/plans/open` holds plans of
findings that somebody still works on; neither `make` nor CI runs them. `make crash-sim` searches with new
seeds. CI does that only when somebody starts the workflow `Crash simulator` by hand.

A step counts when it had its effect: the fault refused, delayed or ended something, the control was
there and took the press, the other program agreed. These count for less, because the rest cannot be
seen with little code. A plan that needs more has to be read with `-v`:

| Step | Counts when | Not known |
|---|---|---|
| `hold`, `pause` | its moment (`when`) came, or at once without one | nothing else is meant to happen |
| `version`, `found`, `upgrade` of an `app` | at once: it is how the installation stands | whether a program came upon it; the checks look at what became of it |
| `account` | the account was in the settings and is gone | whether anybody wanted to use it meanwhile |
| `spoil` and `rot` that change the file | the file is changed on the disk | whether a program has read it since; with the mode `read` that is known |
| `power`, `reboot`, `shutdown` | the machine is without power | whether a write was lost |
| `hide` | the client was told; a phone that is `offline` found a connection broken or refused | whether anything came in the meantime |
| `kill`, `reload` | the program is gone | whether it was in the middle of something |
| a request of the scripted program, or of the runner for a client that lacks the control | it was not refused | whether it was carried out, if its answer was lost on the way |
| `overlook` | one of its three questions was not refused | the other two |
| `answer` of the scripted program | it was sent | an answer that comes too late has met what it was sent to meet |

A plan is data, so one that somebody else wrote can be played. Its `settings` are only the lines that
`dst/sim/settings.json` allows: a `launch.toml` can name commands and files. `real/run.mjs`
also takes messages, titles and controls in one form only.

A plan can name, under `undo`, what takes its repair out again: a patch in `dst/plans/undo`
or a case of `dst/recall`. `make crash-sim-guards` (`dstrecall -plans dst/plans`) builds the
program without each of these repairs and says whether the plan reports it. One that stays
silent guards nothing any more, because the code around it has changed: it was `never
reached`, or `reached, not noticed`. When the simulator broke the run off, nothing is known; an endless
loop counts only for a plan whose `guards` names `spin`. The command ends with an error then. The nightly job
runs it; every patch takes a build. For a patch in Swift, `dstrecall -clients …,ios`
builds an iPhone host of its own, which takes minutes; a patch of nothing but Swift that the host does not
contain, such as a screen, is refused, and so is one when the iPhone takes no part.

`dst/plans/open` holds the plans of defects that are not repaired yet; a run lists such a
defect as known. With the repair, that entry goes and the plan moves up to `dst/plans`.

### A plan that missed its moment

A change that breaks nothing can still move the times and random numbers of a run. A plan
may then go past what it is kept for: its Stop comes after the turn has ended, or its crash
finds nobody. Such a problem has the kind `missed`. The run goes on and everything is
checked, but nothing is known about the defect that the plan is kept for. On a pull request
CI names these plans in a warning and passes; the nightly run and `make crash-sim-plans`
fail, until the plan has a new seed. With any other problem in the same run, the plan fails
everywhere.

To find a seed, change `seed` in a copy of the plan and run the copy with `-plan`, one
number after the other, until it ends without a problem. Then make sure that the plan
gets to its defect again: with `undo`, `make crash-sim-guards` must say `reports it`;
without, compare the steps around the moment in the output of `-v` with what the plan is
kept for. When many plans miss their moment at once, or no seed gets there, look first
at whether the program still does what the step asks for.

## Parts

| Directory | What it does |
|---|---|
| `rtpatch` | Patches a copy of the Go runtime and standard library: seeded scheduling, simulated time, processes that can be killed, system calls handed to `kernel` |
| `globals` | Gives every simulated process its own package-level variables |
| `kernel` | Processes, signals, pipes, files with faults, locks, `/proc`, the network |
| `sim` | Plans, users, faults, the scripted model, the checks, shrinking, films |
| `clients` | The client hosts and the protocol the simulator drives them with (`clients/PROTOCOL.md`) |
| `real` | The same plans on real processes with a real browser |
| `cmd` | The builder, the recall counter and the command that adds up tallies |
| `hits` | The counters that `dstbuild -marks` puts into the program |
| `tally` | What very many runs add up to |

Production code is not changed: the builder uses `go build -overlay`.

## Add a kind of work, a fault or a check

One file `sim/feature_<name>.go` that calls `Register(Feature{...})`:

- `Script` writes directives into a message (`[run 300]`, `[say 5 100]`); `Model`
  says what the scripted model does with them, round by round.
- `User` and `Fault` are weighted moves that add steps to a plan; `Do` carries the
  steps out.
- `Check` runs after everything settled, with the records on disk and what every
  client showed.

Each seed draws a random subset of the features, so features meet in many
combinations. Draw only from the plan's own generator (`g.r`), never from the
clock, a map's order or `math/rand`. A plan must hold everything a replay needs.

A step can wait for a moment: `Step.When` holds a process inside its n-th write
and carries the step out there. That is how races are aimed at. With `at` it
waits for a point in the life of a process instead (`spawned`, `listens`,
`called`, `dying`, `dead`, see `sim/lives.go`), and nothing is held.
`"when":{"owed":2}` waits until two helpers are owed the end of something they
started, which is what a daemon has to make good after a restart.

## The second machine

Runs with the feature `machine` have a second machine, `far`: a `kernel.Machine`
with its own files (`far/` under the run's disk), processes, ports, `/proc`, host
name and hub. The first machine's hub reaches it through the simulated `ssh`
(`sim/ssh.go`), whose remote end runs commands in a small shell
(`sim/loginshell.go`). `"host":"far"` in a `start` step begins a conversation
there; every other step finds it by its number. The link is called `ssh` in
`cut`, `stall` and `vanish`; `far-hub` ends the other hub in some way, `reboot`
takes the power from the machine, and `"when":{"on":"far",...}` waits for a write
of its hub.

## Programs and conversations of other versions

The feature `mixed` puts programs of different versions together and updates them in the
middle of their work, in any order. The code of an older version is not at hand. `sim/older.go`
has a table of novelties instead: what a program that lacks one does not offer when a
connection opens, which methods and parameters it refuses, and which fields it leaves out.
Everything between two programs passes through it.

- `{"do":"version","on":"hub","text":"outline seen"}` says what a program lacks from the start.
  `on` is `hub` (with the daemons it starts), `far` (the second machine), `app` (every iPhone)
  or one iPhone. A web client is as old as the hub that it comes from.
- `{"do":"upgrade","on":"hub","text":"outline"}` installs another program, which lacks what `text`
  names, and that must be things that the one before it lacked too. Daemons that run go on as they
  were. `mode` says how the old hub ends, `for` how long it takes.
- The novelty `protocol` changes the number of the protocol, so both ends must have it or neither.
  A second machine that is too old for the hub is refused, until somebody updates it and presses Connect.

The feature `past` puts conversations on the disk that older versions saved, before anything of this
version has run there. The step is `found`:

- `text` holds the messages, with ` | ` between them. One with `+` before it waits in the queue, one with
  `~` was a steer that the running turn had just taken; neither has run yet, and both must run once.
- `n` is the shape of the record (`shapeText` to `shapeTurns`, oldest first), `for` how the old program
  ended (`endDone`, `endAsked`, `endCalled`, `endTorn`).
- `mode` is any of `fold` (an old checkpoint), `jobs` (a job that ran, a helper of a retired kind),
  `steer` (a reminder no turn had taken) and `pin` (pinned in an index of the old form).

The feature `copies` makes a second conversation of one: `{"do":"fork","chat":1,"n":2,"mode":"edit 0","text":"m5 [say]"}`.
`n` is the number that the copy gets. `mode` is `aside` (all of it), or `edit k` or `defer k` (what comes before the
k-th last message, which is then written anew, or not). `for` says after how long the person asks again if nothing
has come of it. Such a request must not make another copy.

## Rules for checks

- A check states something a person would call wrong. It must hold for current
  code under every fault, or the exception must be documented product behaviour
  (`known`, with the number of the case in `docs/product/friction.md`).
- Never compare wording. Markers (`m3`, `<m3.0#1>`) identify messages and answers.
- When a check fails on current code, first assume that the simulator is wrong.
  Read the trace, then confirm the bug on real processes with `real/run.mjs`.
- `harness` problems mean that a program used something the simulated machine
  does not have, or that a client host failed. Add it; do not ignore it. What Evener itself
  never finishes, such as a page that is loading for ever, is `stuck`. `missed` is only for a step of a plan that was
  not carried out or came to nothing.

## Known differences from a real machine

- Processor time costs nothing: only waiting, the network, slow disks and program
  start-up take time.
- The disk keeps every write that was made before a crash of a process. Writes
  that were never synced are lost only by the `power` fault, which follows ext4 or,
  with mode `lazy`, one that keeps only what `fsync(2)` promises: a rename or a removal
  is in doubt until its directory is synced or 5 s have passed.
- `/tmp` survives a power cut and a reboot, as on a machine that keeps it on its disk. On one that
  empties it or has it in memory, what lies there would be gone.
- `ssh` speaks a protocol of its own. It has OpenSSH's exit codes, messages and
  time limits, but no keys, host keys, configuration files or shared connections.
- One processor: goroutines interleave but never run at the same instant.
- An older version is known by what it does not say or understand, not by its code: mistakes of older
  programs that were repaired since do not occur.
- Of the formats that older versions saved, memory pages, `delegates.jsonl`, questions without call
  ids, archived and favourite rows of the old index, and tool output beside the record are not made yet.
