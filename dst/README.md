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

```bash
go run ./dst/cmd/dstbuild -o /tmp/dst ./cmd/evener   # first build: some minutes
/tmp/dst -clients web,ios,expo -seed 1 -n 100 -j 2   # seeds 1 to 100
/tmp/dst -clients web -seed 87 -v                    # one seed, with every event
/tmp/dst -clients web -seed 87 -shrink               # the fewest steps that still fail
/tmp/dst -clients web -plan plan.json -film run.json # one plan, filmed for the page
```

Useful flags: `-features a,b` (exactly these features), `-keep` (copy the disk to
`ROOT/kept`; client wire logs are in `kept/log/<client>.jsonl`, daemon logs in
`kept/home/.local/state/evener/run/logs`), `-show` (what each client shows at the
end), `-results FILE` (one JSON line per run), `-limit 60s`, `-root DIR` (a
directory of its own for each simulator that runs at the same time).

`dst/cmd/dstbuild -undo fix.patch` builds the program with one past fix taken out
again. `dst/cmd/dstrecall` does that for a directory of past fixes and counts how
many the simulator notices.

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
- The disk keeps every write that was made before a crash of a process. Losing
  writes that were never synced (power loss) is a separate fault.
- One processor: goroutines interleave but never run at the same instant.
