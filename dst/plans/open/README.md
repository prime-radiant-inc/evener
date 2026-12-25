# Open findings

What is known about each defect here that has no finished repair. Drop an entry,
this file's part of it and its patch with the repair; the plan moves up to `dst/plans`.

## helper-woken-for-ever-by-lost-news

A helper starts one turn after the other when the news that woke it is missing
from its transcript: the row in the delegate journal stays, no turn can show it, so
nothing resolves it. This happens after a refused write is taken back, when the
record is destroyed while the helper is unloaded, and at a start when only the
checkpoint beside the transcript still holds the message.

The patch of the same name is an unfinished repair, for commit df737a6231. A row whose
message is in neither the transcript nor the running session is resolved without a turn,
and a turn that ends by itself without showing what woke it parks that row until the
next news or send. Its last edit, in `agent/session_attention.go`, was never compiled.
To do: build, lint and test it, read it again, and replay the plan and other seeds. Not
checked: a turn that fails at the provider again and again for a helper that is unloaded
in between, and whether a destroyed report can be recovered from the helper that sent it.

## edit-of-a-message-out-of-sight

After the daemon dies, the iPhone applies the empty queue before the history that
carries the message, which is out of sight until the read lands. A person who pressed
Edit in that time has its words in the box, does not see it sent and sends it twice.
To do: hold the empty queue back until the history is applied, or answer a refused Edit
with the row that is there, whichever is smaller. The plan is not shrunk and has no
`guards`.

## taken-message-has-no-row

A steer takes a queued message before the iPhone has received the queue that
names it. `PendingRows` keeps a taken message only if its entry is in the queue it holds,
so this one has no row until the session names the steer's words. To do: keep the row of
an own accepted message whose entry an own steer took. Which message vanishes depends on
the build and on `-film` and `-keep`. The plan is not shrunk and has no `guards`.

## The history index after a power cut (no plan)

`meta.json` replaces its predecessor without a sync of `items`, so after a power cut a
finished command can stand as interrupted, without its output, until something rebuilds
the index. `adopt` in `internal/transcriptindex/index.go` compares only counts and sizes.
To see it: open an index up to a running command, append its result, open again, put the
old bytes of `items` back, append the rest and open again. Random power cuts did not
reach it in 392 runs. To do: at load, compare each item that the update log names with
its record and rebuild when the record is older, without a change of the saved format;
measure the load of 10,000 entries before and after. Not checked: whether every record
says how new it is.

## Two messages that leave the queue at once (no plan)

When an earlier message of this phone and a later one of another client leave the queue
together, `PendingRows` shows the later one first until the session names their turn or
steer. Seen in a throwaway test, never in a run.

## Older plans

`clear-drops-what-stop-held` needs new steps, because Clear is not on offer at that
moment any more. `answer-to-a-job-on-a-full-disk` and `copy-has-no-tasks` end without a
problem and prove nothing as they are.
