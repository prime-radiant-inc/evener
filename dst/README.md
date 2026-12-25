# Crash simulator

`dst` runs the real hub, the real session daemons and the real web, Expo and
iPhone clients together on one simulated machine. One seed decides everything:
the plan, the order in which goroutines run, the clock, the network, the disk
and the faults. The same seed gives the same run, byte for byte, so a failure
found once can be replayed, filmed and cut down.

At the end of a run everything is repaired, the installation settles, and what
every client shows is compared with a client that has never been used, with the
files on disk, and with what the plan sent and the model answered. Nothing may
be lost, repeated, out of order, stuck, or shown differently in two places.

## Run it

Linux only. The simulator needs root (or `CAP_SYS_ADMIN`), because every run gets a
disk in memory that it mounts for itself alone. Start it in the root of a checkout
with the JavaScript packages of `cmd/evener-hub/frontend` (for `web`) and
`mobile-native` (for `expo`) installed.

```bash
go run ./dst/cmd/dstbuild -o /tmp/dst ./cmd/evener   # first build: some minutes
/tmp/dst -clients web,expo -seed 1 -n 100 -j 2       # seeds 1 to 100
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

The web and Expo clients are bundled on first use. After a change to their code, set
`DST_REBUILD=1` for one run, or the simulator goes on with the old bundle. After a
change to the iPhone code, run `build.sh` again: a host that was built from other
sources refuses to start.

The last line counts the runs, those with problems, and those in which the model never
finished an answer. Such a run has tried next to nothing: many of them mean that plans
do not get as far as they should.

Useful flags: `-twice` (run each plan again at other memory addresses and report a
difference), `-plan DIR` (every plan in a directory), `-features a,b` (exactly these
features), `-want REGEX` (with `-shrink`: the problem to keep), `-keep` (copy the disk to
`ROOT/kept`; client wire logs are in `kept/log/<client>.jsonl`, daemon logs in
`kept/home/.local/state/evener/run/logs`), `-show` (what each client shows at the
end), `-results FILE` (one JSON line per run), `-limit 60s`, `-root DIR` (a
directory of its own for each simulator that runs at the same time).

`dst/cmd/dstbuild -undo fix.patch` builds the program with one past fix taken out
again. `dst/cmd/dstrecall` does that for a directory of past fixes and counts how
many the simulator notices. `dst/recall` holds forty of them, each as the patch that
takes the fix out of the present code. The patch is all a case has: what the fix was
for, and how to provoke it, stays out, because the simulator must find it by itself. A
change to the code around such a fix changes the patch with it; one that no longer
applies is reported as not built.

`dst/plans` holds the plans of defects that are fixed. `make crash-sim-plans` replays
them, and CI does so on pull requests; every one must end without a problem. When a
defect is fixed, add its plan here, with times instead of counted disk writes, so that
it still means the same after the code has changed. `make crash-sim` searches with new
seeds, as the nightly CI run does.

## Parts

| Directory | What it does |
|---|---|
| `rtpatch` | Patches a copy of the Go runtime and standard library: seeded scheduling, simulated time, processes that can be killed, system calls handed to `kernel` |
| `globals` | Gives every simulated process its own package-level variables |
| `kernel` | Processes, signals, pipes, files with faults, locks, `/proc`, the network |
| `sim` | Plans, users, faults, the scripted model, the checks, shrinking, films |
| `clients` | The client hosts and the protocol the simulator drives them with (`clients/PROTOCOL.md`) |
| `real` | The same plans on real processes with a real browser |
| `cmd` | The builder and the recall counter |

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
and carries the step out there. That is how races are aimed at.

## The second machine

Runs with the feature `machine` have a second machine, `far`: a `kernel.Machine`
with its own files (`far/` under the run's disk), processes, ports, `/proc`, host
name and hub. The first machine's hub reaches it through the simulated `ssh`
(`sim/ssh.go`), whose remote end runs commands in a small shell
(`sim/loginshell.go`). `"host":"far"` in a `start` step begins a conversation
there; every other step finds it by its number. The link is called `ssh` in
`cut`, `stall` and `vanish`; `far-hub` ends the other hub in some way, `reboot`
takes the power from the machine, and `"when":{"on":"far",...}` waits for a write
of its hub. With the feature `mixed`, a step `version` on `hub`, `far-hub` or
`daemon` (the daemons of both machines) makes those programs older: they lack what
`text` names. The rest of their code is the same.

## Programs and conversations of other versions

The feature `mixed` puts programs of different versions together and updates them in the
middle of their work, in any order. The code of an older version is not at hand. `sim/older.go`
has a table of novelties instead: what a program that lacks one does not offer when a
connection opens, which methods and parameters it refuses, and which fields it leaves out.
Everything between two programs passes through it.

- `{"do":"version","on":"hub","text":"outline seen"}` says what a program lacks from the start.
  `on` is `hub` (with the daemons it starts), `far` (the second machine), `app` (every client)
  or one client.
- `{"do":"upgrade","on":"hub","text":"outline"}` installs another program, which lacks what `text`
  names. Daemons that run go on as they were. `mode` says how the old hub ends, `for` how long it takes.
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
k-th last message, which is then written anew, or not). `for` says after how long the person asks again if the client
reports a failure. Such a request must not make another copy.

## Rules for checks

- A check states something a person would call wrong. It must hold for current
  code under every fault, or the exception must be documented product behaviour
  (`known`, with the number of the case in `docs/product/friction.md`).
- Never compare wording. Markers (`m3`, `<m3.0#1>`) identify messages and answers.
- When a check fails on current code, first assume that the simulator is wrong.
  Read the trace, then confirm the bug on real processes with `real/run.mjs`.
- `harness` problems mean that a program used something the simulated machine
  does not have. Add it; do not ignore it.

## Known differences from a real machine

- Processor time costs nothing: only waiting, the network, slow disks and program
  start-up take time.
- The disk keeps every write that was made before a crash of a process. Writes
  that were never synced are lost only by the `power` fault, which follows ext4 or,
  with mode `lazy`, a file system like XFS.
- `ssh` speaks a protocol of its own. It has OpenSSH's exit codes, messages and
  time limits, but no keys, host keys, configuration files or shared connections.
- One processor: goroutines interleave but never run at the same instant.
- An older version is known by what it does not say or understand, not by its code: mistakes of older
  programs that were repaired since do not occur.
- Of the formats that older versions saved, memory pages, `delegates.jsonl`, questions without call
  ids, archived and favourite rows of the old index, and tool output beside the record are not made yet.
