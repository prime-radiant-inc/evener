# Open work of the web search

The search is paused. This is what is open, for whoever goes on with it. Delete
this file once nothing in it is open.

## Defects without a finished repair

- **2750954**, `old-tools-after-a-goal.json`: About keeps showing the old tools
  after a goal is set or cleared, or the model is switched. A repair with two
  tests is in commit a0e2cf1c1d, reachable from this branch but not in its tree.
  Its tests pass with `-race`. Not done: a review, neighbouring tests, the replay
  of the plan, the pick.
- **2753590**, `tools-differ-after-two-hub-versions.json`: About lists other tools
  than a fresh page. Not judged. Probably the same cause as 2750954: replay it
  with that repair first.
- **2751264**: the card of a helper on the web stays one turn behind when the
  helper runs once more just after its session was resumed. Replay it on the
  newest combined head; if it is clean there, nothing is needed, otherwise a line
  in `docs/product/friction.md`.
- Lines still missing in `docs/product/friction.md`: an image that lives as a file
  in the working directory of a helper without metadata; a refresh of the model
  list that a resync overtakes (check in the code first that this is still so).

## Judged

- **2753482**: a mistake of the simulator, repaired on this branch. One page showed
  the project folded and the other did not.
- **2965** of the recall cases: today's program cannot get there. The page repeats
  its own first connection, so only a protocol refusal closes it for good, and the
  button there reloads the page. Nothing replaces the client in an open page.
- **2219** of the recall cases: missed, no change planned.

## Recall runs that were stopped

- Pass on the old head, seeds from 5000000: ten cases done. 2577ff25 was stopped
  in the middle, 2654 and 2748 did not start.
- Work on the current head, web only, seeds from 2760000: 2219 and 2965 done, 3277
  stopped in the middle. 3413, 3485, 8373 and 3569 did not start.
- Reports that the clean program shows too were only counted (63 in the cases done;
  one seed can count in several cases). The program keeps the seeds of the last
  batch of a case only. Known so far: 5000212, "overview jobs" of a web page differs
  from a fresh page. From last batches, not compared with the clean program one by
  one: 5000280, 5000154, 5000374, 5000305. The others have to be found again by
  running the same seeds; `dstrecall` should write them down.

## This branch and the combined branch

A merge of the two has conflicts in `dst/sim` (wire.go, survey.go, check_stops.go,
clienthost.go) and in files where the combined branch has a later form of a commit
of this branch. The combined form is the right one for product code. In `dst/`
compare each place: the commits f03b3117a9 dca89c16c5 b76abd470a 0df3748e8f
5c661774ec 0216ae4c6c dc993c517c 63e180844f 976b8dceb9 fd9fcf4d09 2b97cd2081 have
lines that the combined branch lacks at 7f5bf1fe6b.
