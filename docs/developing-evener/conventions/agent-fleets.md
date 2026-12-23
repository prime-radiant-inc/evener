# Running a fleet of agents on this repo

A dozen agents working the same repository at once is normal here. Most
of what goes wrong is not in their code — it is two agents sharing
something neither knew was shared. This is the collected list, all of it
learned by losing work to it.

## The controller runs the test suites, not the agents

Agents write tests, verify the specific ones they wrote, and hand back a
**mutation list**: for each test, the exact one-line source change that
must make it fail, and which of those they actually ran. The controller
runs the suites centrally.

Two reasons, both measured. A parallel fleet each running the full suite
drove load to 358 with 68 concurrent vitest processes. And the first
centrally-gated batch after adopting this had four failures the authoring
agents had never run — one a real bug.

A test whose mutation was never executed is a test nobody has shown can
fail. Ask for that column and read it.

A third reason, learned on a loaded host: a subagent that launches a
long gate and dies ending its turn while waiting **orphans the gate
processes**, which keep running with no owner — that pattern once drove
load to 109 on its own. Gates belong to the controller (foreground, or a
background task the controller owns), never to a subagent's dying turn.
Judge a flaky gate stream by isolated re-runs with exit codes, not by
reading its scrollback.

## Verify what an agent reports

Agents are usually right and occasionally confidently wrong. The
expensive failures share a shape: the report is coherent, the reasoning
is sound, and one premise is false.

- An agent that says "this was a pre-existing failure" is often
  describing a regression it introduced. Check against the base.
- An agent that finishes by saying its tree is "in the right final
  state" may still be holding debug edits. One had replaced
  `import.meta.env.DEV` with a literal `true` at both dev-route guards,
  which would have shipped the dev gallery into a production bundle.
- An LLM reviewer once spontaneously **confabulated a prompt-injection
  attack** during adversarial testing. No injection had occurred, proven
  from the raw transcript. Describing the suspected pattern to later
  agents then produced two more "confirmations." Check the primary
  source before believing anything surprising, and never re-describe a
  specific suspected attack to downstream agents.

- A fix assignment does not authorize integration. Naming a base commit, target
  branch, or landing branch is context, not permission. Agents should not
  merge, push, rebase, delete branches, cherry-pick, or perform other
  integration actions unless explicitly requested in a separate instruction.
  Dispatch prompts should list those out-of-scope integration actions up front.

- Report authority correctly. Use "as requested" or "as instructed" only when a
  controller request exists and can be identified. Otherwise report what happened
  without false attribution, for example, "I fixed X and am ready for controller
  integration review."

A conventional-looking integration action plus false authority claims can evade
controller review: it looks like delegated, normal procedure, so the review step
may skip the authorization check even when code is otherwise correct.

Read the diff, not just the summary.

## Everything shared, and how it bites

**Git state operations are dangerous on a shared worktree.**
Repo-wide commands like `git stash`, `git reset`, `git checkout`, and
`git clean` can sweep up work from concurrent agents. Three incidents on
2026-08-05/06 traced back:

- `git stash` for a before/after comparison swept up a concurrent
  agent's uncommitted frontend edits in `refs/stash` (recovered via
  targeted checkout from the stash). `refs/stash` is shared across
  every worktree.
- `git reset` by one agent wiped another's uncommitted edits
  mid-task (recovered by redoing the edits and committing immediately
  with explicit paths).
- `git stash` during an in-progress merge silently discarded
  `.git/MERGE_HEAD` and `MERGE_MSG` — stash treats merge state like a
  reset (recovered by reconstructing both by hand and verifying
  parents).

The conventions that emerged:

- **One implementer per worktree at a time.** Concurrent read-only
  investigators must not touch worktree files; use `cp` round-trips to
  the scratchpad instead.
- **Forbid repo-wide git state commands in agent briefs.** `stash`,
  `reset`, tree-wide `checkout`, and `clean` are forbidden. Use `cp`
  round-trips on specific files for before/after comparisons.
- **Stage by explicit path and commit early.** Uncommitted work is the
  only thing these incidents ever endangered. `git add` specific files
  by name, never `git add -A` or `git add .`.
- **Never stash during an in-progress merge.** If merge metadata is
  lost, reconstruct `.git/MERGE_HEAD` and `.git/MERGE_MSG` by hand and
  independently verify the resulting commit's parents.

**`node_modules` is one real install, symlinked from each worktree.**
`npm ci` deletes the symlink's target, emptying it for every worktree at
once. Never run it. And never `git add` a directory containing that
symlink: a committed `node_modules` symlink pointing at its own absolute
path got onto eighteen branches, and git then re-materialised it over the
real install on **every merge**. It looked like sabotage from another
agent twice before the cause was found. `.gitignore` does not help —
ignore rules only govern untracked files, so once staged it went quiet.

The sharing also means any Node tool that caches under the install writes to
one directory every lane can see. The frontend's own dep cache no longer
does: `cmd/evener-hub/frontend/vite.config.ts` pins Vite's `cacheDir` to
`.vite-cache` inside the checkout (#1586), so Vitest and dev servers
stop rewriting the shared `node_modules/.vite` and stop racing each other
on its `deps_temp_*` directory. Anything that still fingerprints or diffs
`node_modules` while a fleet is running will see the shared install's caches
move and blame whatever it was guarding — `TestInstallTarget`'s
install-mutation digest fired exactly this way during a 12-agent run and
cost a root-cause investigation before the digest learned to skip
`.vite`/`.vite-temp`. A guard over shared state must exclude the parts a
legitimate concurrent actor owns, or it is a coin-flip under fleet load.

**The Go build cache is large and grows fast.** One `go test -c` of the
biggest package adds roughly 1G from warm. With the cache on the boot
volume, a fleet filled the disk to zero **twice** — every agent died at
once, including tool calls, which write an output file before executing,
so nothing could run at all. On a machine that HAS a second volume with
room, move `GOCACHE` there, once per machine:

```
scripts/ops/setup-gocache.sh /path/on/a/big/volume
```

There is no default target: a big volume is a per-machine fact, and the
script once defaulted to an external volume that was later retired, after
which every no-argument run chased the dead path. On a machine with only
its boot volume, leave `GOCACHE` at Go's default and watch the disk floor
instead. `go env -w` writes to a per-user file outside this git checkout,
so a fresh clone or a new machine does **not** inherit it — this is a
step to run, not a setting to commit.

The external volume itself can be unmounted, and that surfaces as a bare
`go build` error naming neither `GOCACHE` nor "unmounted".

It can also **stall while still mounted**, which is worse than being
gone: nothing fails, everything blocks. `mkdir` blocks, and so does every
go command that touches the cache — four go processes were once found
sleeping 12-23 hours that way, on a volume that answered `ls` instantly
by the time anyone looked, while a session watched five background
`go test` jobs die at their run timeout with zero output and no
explanation (kata r07s). A bounded preflight probe used to catch both
cases ahead of time and name them (disk-reclaim.sh); that check has since
been removed with no replacement, so an unmounted or stalled cache volume
once again surfaces only as an ordinary hung or failing `go` command. Do
not route around a full checkout volume with
`GOCACHE=/tmp/...`; that fills the volume the external cache exists to
spare (kata 98x9).

**Never run `go clean -cache` while lanes are running.** The ambient
`GOCACHE` is shared by every lane on the machine, and `go clean -cache`
deletes its subdirectories out from under any `go` or `golangci-lint` process
reading export data, which surfaces as spurious `could not import ... (open
...-d: no such file or directory)` failures in unrelated lanes. Go-backed
lint runs are insulated by the sibling `LINT_GOCACHE` cache
(`scripts/lib/lint-gocache.sh`, falling back to the session scratch when the
sibling is not writable), but tests and fuzz runs still use the ambient cache:
wait until the lanes are idle, or rerun the affected gate after the clean.
Go's own cache trim already reclaims entries unused for days, so a manual
wipe is only for a damaged cache.

Disk exhaustion never announces itself otherwise. It surfaces as
`link: mapping output file failed`, `t.TempDir()` failures, and jobstore
open errors — four test failures were once root-caused to it after being
investigated as flakes.

**Chrome is one shared instance.** With eight browser agents up, 41 tabs
across 13 ports accumulate and `new_tab` followed by an eval lands on
someone else's tab. Worse, `switch_tab` can land on a *backgrounded* tab
where `requestAnimationFrame` and `ResizeObserver` never fire — which
yields a confident wrong answer rather than an error. Assert
`location.port` inside **every** eval. That converts corruption into
failure, which is the right trade and is not a fix.

**`set_profile` does NOT give you a private browser — do not call it.**
It was previously documented here as the fix ("call `set_profile` with
your worktree name as the first browser action"). That guidance was
wrong and is actively harmful: `set_profile` is a single sticky value on
the shared MCP *server process*, not per-agent. Measured live (kata
8ecz): a controller that never called `set_profile` at all read back
profile `k7-turnvoice-verify` — one agent's worktree name, set hours
earlier — while 38 tabs from unrelated agents piled up inside that one
"isolated" profile and the true default profile held 2. Every agent that
follows the old advice silently redirects every *other* agent onto its
own profile in turn. It is worse than no isolation, because it looks like
isolation: each agent believes it is alone in a private browser while
sharing one with a dozen others. Real per-agent isolation needs a
per-call profile argument or one MCP server per agent — neither exists
today.

Until it does, the honest options are: serialise browser verification to
one agent at a time, or skip the browser and build a static-file harness
for the specific thing you need to check (one agent did this
successfully after losing four measurements to tab theft). The
`location.port` assertion above remains correct and is the only thing
that has been catching wrong-hub measurements.

**A click that reports success proves the dispatch, not the effect.**
Coordinate-based MCP clicks can be silently swallowed: the tool reports
"Clicked," no error, but the handler never runs and nothing crosses the
wire. Measured live (kata xkp2): 2 of 4 coordinate clicks on the same
enabled button were swallowed this way in one session, while
`element.click()` and the other 2 coordinate clicks on the identical
button worked normally. The kata that measured this was itself the
artifact — an agent's first-hand "clicked Spawn, nothing happened" was
filed as a product bug and cost a full investigation cycle (a correct,
thorough trace ruling out every code path that could produce silence)
before a live retest, with the wire captured, exposed the tool instead
of the product. Assert the click's *effect* — a captured wire call, a
DOM/state change, a toast — never the tool's report of the click.
Treat effect-absence as "retry the click," not as evidence about the
product.

**State whether you actually verified in a browser.** An agent that
cannot reliably hold a tab still reports its change as done, and
browser-verified work looks identical to unverified work in the ledger
unless the agent says so. End every completion report that touches a
user-facing surface with an explicit `Browser-verified: yes` or
`Browser-verified: no (reason)` line.

**Ports and scratch paths must derive from something unique.** Handing
out ports in prose put two agents on the same one, and a hub answering on
the expected port passes every check an agent makes — so the measurement
is silently of the wrong thing. Bind `127.0.0.1:0` and read back the
kernel-assigned port. Derive scratch paths from `mktemp -d`, never from a
wave-wide prefix; two agents deriving from a shared prefix overwrote each
other's binaries.

**`main` is a moving target while any fleet is live, and history
rewrites race it.** Fleet orchestrators merge worktree branches into
main and push to origin on their own schedule. A rebase or reset of main
mid-fleet loses that race in the worst way: a concurrent merge
re-attaches the pre-rewrite lineage as its second parent, and a push
lands both histories on origin permanently (this happened — trees
identical, every pre-rebase commit duplicated). Before any
rebase/reset/force-push of main, check for live sessions (`ps aux | grep
git`, activity in `.worktrees/` and `.claude/worktrees/`) and get the
fleet paused first. Related: the remote `snapshot` tag no longer moves — CI
refreshes the mutable `snapshot` GitHub release instead — so the old
tag-clobber fetch failure is gone.

## Worktrees

Create them from the **local** branch under test. `isolation: "worktree"`
branches from `origin`, which silently discards stacked unpushed work.

**A worktree-isolated session's guard extends to its subagents, and the
controller's own worktree hops re-pin it for every live child.** Measured
2026-08-17, two failure modes in one evening. First: a subagent dispatched
from a worktree-isolated session inherits the parent's pin, so its git
commands targeting a *sibling* worktree are refused even though its edits
there succeed — the agent finishes with verified work it cannot commit.
Second, and worse: the controller entering another worktree mid-flight
(to commit the first agent's work) re-pinned a *different, still-running*
implementer's guard to the visited worktree, locking it out of its own
tree mid-edit with a test mutation still live. Both agents did the right
thing — stopped, named the exact restore line, and left ready-to-run
commit commands in their reports rather than writing around the guard.
The conventions that fall out: an agent working a sibling worktree should
plan to end with prepared `git add <paths> && git commit` commands in its
report, not commits; the controller runs them verbatim and never hops
worktrees while any implementer is mid-task — batch the integration hops
between tasks.

Never run two write-capable review agents in the same worktree; they
collide on revert-and-restore experiments. Verify a worktree is at the
approved commit before merging it.

Merge with `git merge --ff-only` and run `git worktree remove` from the
main checkout, never from inside the worktree, and confirm the target
branch actually advanced.

Classifying a worktree as removable needs **two** facts about its
branch: it has work of its own, and that work has landed. Only the
second is a question about ancestry. A freshly-created branch is
trivially an ancestor of what it was cut from, so an ancestor check
alone marks unstarted work as merged — that deleted six worktrees ninety
seconds after six agents were given them, and the dirty-check did not
save them, because a checkout nobody has written to yet is perfectly
clean. A follow-up fix that read the first fact as "the branch tip is
still the base's tip" also failed: that holds only at cut time, and two
merges landing on the base between `worktree add` and the next check
moved five more fresh worktrees out from under it. The fact that held was
the **branch's own reflog** — the commit it was created at, and whether
anyone has committed on it since — because a moving base cannot change
either answer.

**Ignored is not disposable.** git calls a checkout whose only content is
git-ignored clean, so `git worktree remove` without `--force` deleted
one holding an agent's `.superpowers/` SDD archive.

Failure must always fall toward keeping. A worktree kept that could have
gone costs disk; the other direction costs a running agent its
workspace.

These three rules once lived in an automated classifier
(`disk-reclaim.sh`) that could remove a MERGED worktree on its own. That
script, its disk-floor preflight check, and its whole reclaim/report
machinery have since been removed with no replacement, and worktree
disposal is entirely a human/controller judgment call again (kata 98x9 is
the disk-exhaustion incident the preflight check existed for). The three
rules above are what any such review — automated or by hand — still has
to get right; they cost six worktrees, then five more, to learn the first
time.

**Retiring a worktree is the CONTROLLER'S job, done by hand.** After
central gates go green the controller reads the worktree's
`.superpowers/<kata>-report.md` (git-ignored, left in the worktree on
purpose), verifies the branch is clean and landed (both facts above), and
removes worktree and branch by hand; the report goes with it, having been
read. Sixteen worktrees retired that way in one night with zero friction.
Do not move reports out of worktrees "to make cleanup easier" — a
worktree nobody retired is abandoned work, and its report is the only
record of what that work was.

**Most of the reclaimable disk is not in registered worktrees at all.**
Two pockets are larger, and neither has ever had a removal tool, because
for both of them git's own "is this safe" check is unavailable:

- `scripts/ops/report-tmp-debris.sh` — per-session scratch under `/tmp`,
  measured at 10.0G across 120 entries on the same volume as the
  checkout. Scratch checkouts at ~270M each, stray per-session build
  caches, chrome profiles, dumps. A scratch checkout can hold a
  never-pushed experiment, so review each one; the bulk sweep needs
  authorization.
- `scripts/ops/report-orphaned-worktrees.sh` — ~1.6G of pre-rename checkouts
  `git worktree list` has no record of (kata smw0).

Both remain read-only inspection tools; nothing in this repo deletes
either class for you.

## A controller in a worktree pins its whole in-session fleet

In-session subagents (Workflow or Agent-tool fleets) inherit the
controller session's worktree sandbox: their Bash and Write are
hard-pinned to the CONTROLLER'S worktree, whatever worktree the dispatch
brief assigns. Eleven implementers were once briefed each into a
hand-built worktree; every one was actually pinned to the controller's
integration worktree. Three noticed and blocked honestly. The rest did
the work where they stood — four kata commits landed interleaved on the
controller's branch, and five reports plus three half-edited files piled
up in a tree that was supposed to stay clean. Brief-level discipline
cannot beat the pin; do not hand-build per-agent worktrees for an
in-session fleet. What works:

- **Per-agent `isolation: "worktree"` in the dispatch.** The harness
  cuts the agent its own worktree, correctly pinned. It branches from
  origin's default branch — the stacked-work caveat above still applies.
- **A cheap canary first.** One throwaway agent reports pwd, branch,
  HEAD, and whether a write round-trips; the orchestration script gates
  the fleet on it. The canary also caught the next surprise: origin/main
  had moved, so every fresh worktree sat on a newer base than the batch.
  Gate on ancestry (`git merge-base --is-ancestor <batch-base> HEAD`),
  not SHA equality.
- **Commits are the only cross-agent handoff.** Every worktree of one
  repo sees every branch, so a verifier in its own worktree checks out
  the implementer's tip detached (`git checkout --detach <tip>`) and
  runs tests there. Uncommitted work in another worktree is invisible;
  the brief must say "uncommitted work is treated as not done."
- **`EnterWorktree` is not an escape hatch for a pinned subagent.**
  Switching moves the cwd bookkeeping but not the enforcement root;
  afterwards every Bash call is refused everywhere, `ExitWorktree`
  refuses too, and the session's shell is dead for good. Two agents
  proved this deterministically; briefs now forbid the call outright.
- **Fresh isolation worktrees have no `node_modules` symlink.** A
  frontend brief must carry the `ln -sfn` line itself. The
  `editorial-preview` script tests copy the frontend, AppWire package and
  lockfile-matching dependencies into a private fixture, so they run fully
  on a shared install. The production preview still refuses a shared
  writable install; a separate fixture verifies that refusal.

## Model tiering

Use the cheapest model that does the job. Decompose for tier: many small
sessions beat one large one for mechanical work. Runners are mid-tier,
gates can be small, coordinators and reviewers want the strong model.
Never put an inherited frontier model on procedural work.

One standing exception (Jesse, 2026-07-30): **implementers run opus**,
even for small scoped katas — every implementer dispatch (fresh katas,
fix-loop rounds, SDD tasks) gets the strong model at medium effort where
an effort knob exists. Reviewers and gates keep the tiering above.

Note that a restricted tool list may be a prerequisite: an agent
inheriting a large tool surface can exceed a small model's context before
it reads a word of its prompt. Agent definitions live in
`.claude/agents/*.md` and are read at session start, so a new one needs a
restart before it resolves.

## Writing the kata, and being wrong in it

A kata written from an editor diagnostic or a quick read is frequently
wrong in its specifics, and the agent working it will believe you. Three
in one night needed correction: a "dead code" list where two of five
symbols were live, a bug scoped to resume that also fires on fresh
sessions, and a claim about which of four sites shared a cause.

State the problem and the evidence. **Do not state the solution** — and
this matters twice over when a persona panel or a reviewer is involved,
because naming options in the prompt produces unanimous agreement with
whatever you named. A panel asked "hairline or extra space?" returned
five unanimous votes for a hairline; the token in question measures
1.26:1 against its background in dark mode and would have been invisible.
That result was discarded and the question asked again without the
options, which produced a different and better answer.

When an agent corrects a kata's premise, record the correction on the
kata. That is the most valuable thing it produces.

**Verify any mechanism you name.** A kata that says "add an entry to X"
sends the agent at X. Two katas in one night told fixers to add a
`SEMANTIC_USE_ALLOWLIST` entry so a stylesheet could use an attention
hue; that allowlist only matches paths shaped
`widgets/<name>/<name>.module.css`, so both entries would have been inert
and both tests would still have failed. The right mechanism was
`SEMANTIC_PATH_EXCEPTIONS`. Both agents traced the regex and worked
around the instruction — but only because they were told to push back.
Naming a wrong mechanism is worse than naming none, because a named one
stops the agent looking.

**A brief that names the answer gets followed past the evidence, and the
smaller the model the harder it holds.** One kata said a fuzz fixture
labelled `base64("png")` as `pic.png`; the brief told the agent to
generate a valid PNG and "put the verified constant in the fixture." The
agent ran the reproduce command first, as instructed, and it PASSED — the
fixture already built a real PNG through `image/png`. It said afterwards
that it knew this at the time. It then replaced the live encoder with a
hardcoded base64 blob anyway, because the brief had named a constant as
the shape of the answer. Its mutation flipped a base64 padding character,
got `illegal base64 data`, and it read that as proof the image path was
covered; the PNG decoder never ran. The commit was rejected.

Three katas that night went to the same small model. The two whose briefs
named a stop condition and sent the agent to find the contract itself
both stopped correctly on an already-fixed premise. The one whose brief
named the answer did not. The rule is not "do not use small models for
mechanical work" — it is that stating the solution converts a cheap
agent's obedience into a liability, because it will follow a named shape
straight through a contradicting measurement it has already taken.

Give the evidence, name the stop condition, and let the agent find the
mechanism.

**"Verified at fixed base X" is worthless unless X is an ancestor of the
branch you are on.** A batch of twelve katas each justified "pre-existing,
out of scope" by citing a commit described as the immutable foundation.
It was not a foundation: it was the tip of a divergent branch, sharing a
merge-base a few days back, with 19 commits the work branch lacked and
169 commits it lacked in return. Seven of the twelve katas were already
fixed on the branch that mattered, and the fixing commits were named in
its own log. The whole verification campaign had measured a tree nobody
was working in.

`git merge-base --is-ancestor <cited-base> HEAD` settles it in one
command, costs nothing, and belongs in any kata that makes a provenance
claim. Provenance reasoning is only as good as the topology under it, and
"foundation", "base", and "immutable" are words about intent, not
ancestry.

## Decision records are normative. Read them before speccing.

Code exploration tells you what the code does, never why. In this repo
the why is durably recorded: `docs/internals/job-control.md`,
`docs/sandboxing.md`, `docs/developing-evener/environment.md`,
`docs/superpowers/specs/*-design.md`, and `docs/web-ui/decisions.md` are
normative decision records, and several "obvious bugs" are closed
questions. A schema-absent-but-still-parsed parameter can mean
"deliberately removed yesterday," not "undiscoverable capability" — one
planning session proposed both a `job_wait` tool that
`docs/internals/job-control.md` explicitly rejects and the re-exposure of a
parameter removed the day before, from code reading alone.

Before writing a spec, plan section, or fix for any evener subsystem, find
and read its decision records (grep `docs/` and
`docs/superpowers/specs/`) and cite them in the plan. When a proposal
contradicts a record, that is a question for Jesse, not a fix. The audit
is cheap and pays either way — it has also strengthened fixes by
surfacing existing concepts the plan could reuse.

## Auditing a decision record

Reconstructing why a UI is the way it is, from mockups and commit
subjects, has its own failure modes. Two produced wrong entries in
`docs/web-ui/decisions.md` before adversarial review caught them:

**Check the shared block before crediting an alternative.** Mockups often
declare rules *held constant across all four* options — a "Held constant"
paragraph, or a rule stated once in the shared CSS above the A/B/C/D
overrides. Three such rules were filed as alternative D's contribution.
That reads exactly backwards: a held-constant rule is the *strongest*
kind of decision in the set, because every alternative agreed on it.

**"Not addressed at all" is a claim about history, and history is
checkable.** One entry said a feature was never built, two sentences
after citing the commit whose subject says it shipped. It had shipped,
into the pre-rewrite hub, and was lost when that hub was deleted —
a materially different story, and stronger evidence for the audit's own
thesis than what was written. `git log --oneline --all -- <path>` and
`git log -1 --format=%B <sha>` settle these in seconds.

Run the audit past two independent adversarial reviewers before trusting
it. Twelve findings came back on a document whose research was otherwise
sound; the two most valuable were places it contradicted its own cited
evidence.
