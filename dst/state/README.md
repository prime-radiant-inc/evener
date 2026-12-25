# State of the work on cheaper runs, paused on 2026-12-25 at 18:46 UTC

For whoever goes on with it. Nothing here belongs on another branch.

## Client mix: browser and iPhone

Measured on the old build e077971, which still has known defects: seeds 4070000
to 4070149, three runs at a time on 4 cores while other work was running.
"Kinds" are groups of messages that are alike (the first problem of each kind in
a run, as `dst/tally` counts them), so one defect can count several times.

| `-clients` | CPU s, all | CPU s per run | failing seeds | kinds | kinds per CPU hour |
|---|---|---|---|---|---|
| `web` | 1294 | 8.6 | 34 | 23 | 64 |
| `ios` | 305 | 2.0 | 3 | 4 | 47 |
| `web,ios` | 893 | 6.0 | 16 | 10 | 40 |

The simulator itself reports 36 failing seeds for `web`. The other two, 4070057
and 4070095, ended with "the simulator failed: took too long" and have no message
to group. Why is not known: a real standstill, or the load of the machine.

This is not enough to propose shares. The iPhone had a quarter of the browser's
CPU time and three failing seeds. The costs are those of the old build.

To do: on e077971 `-clients ios -seed 4070150 -n 500`, so that both had about the
same CPU time; then the cost on the current head, seeds 4082000 on, 400 runs with
`ios`, 200 with `web`, 200 with `ios,web`, with `-sum` and `-results`. Neither has
a result yet. Then the split of ten million runs over clients, machines and mixed
versions, with core hours, for `crash-sim-campaign.yml` (20 jobs at once, 6 hours
a job). `python3 mixeval.py web=FILE ios=FILE` evaluates the output of `-q`.

## Browser: rows missed after a lost read

578 plans aimed at this found nothing on a tree WITHOUT the repair, so they do
not reach the defect and say nothing about the repair:

- 68 and 270 plans, one conversation, the browser's connection cut twice, the
  second time after its n-th message. Also clean with the repair (a2ca79a31a).
- 240 plans, a conversation on the second machine, its link cut or stalled two
  to five times. Not run with the repair.

By reading, the defect needs a read that fails while the browser stays connected
and updates go on arriving. No plan here produces that.

## Requests that name a session only by its ref (friction case C15)

`c15/` holds 24 plans: another client clears the session, this one acts before it
has heard of it; the `-lost` ones also lose the connection. `c15-lost/` holds
those in which the connection breaks around the answer. They show what happens
and fail for no reason of their own. The repair waits for the owner's decision.
