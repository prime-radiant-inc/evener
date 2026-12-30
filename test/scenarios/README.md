# Agentic Test Scenarios

Use these cards to test Evener end to end. Check the same outcomes
even if a button moves. Start with the [scenario index](INDEX.md).

## What goes in a scenario

Each `.md` file under `test/scenarios/` is one scenario. The shape is
loosely:

- **What this covers** — name the behavior and the regression to catch.
- **Pre-state** — what needs to be true before the agent starts.
- **Steps** — narrative actions described by intent, with concrete
  commands or tool calls. Reference real file paths, real UI labels.
  Avoid brittle selectors (`#nav > li:nth-child(3)`); prefer labels
  the user sees.
- **Expected** — what the agent should observe at each step. Spell
  out the falsification condition: "if you see X instead, the test
  fails."
- **Cleanup** — what to restore so reruns are hermetic.
- **Sharp edges** — known footguns, timing dependencies, ordering
  caveats noted during recording.

If a scenario is genuinely simple, half of these can be one line each.
Don't pad.

## Citing a contract

Cite a place in a file by a name that lives **inside** the file, never
by a line number. A line number is invalidated by any edit to the file,
silently: the citation still parses, still looks precise, and now points
at an unrelated line.

- **Prose (`.md`)** — the doc path in backticks, followed immediately by
  the quoted section heading and/or the quoted phrase you are leaning
  on: ``` `docs/internals/job-control.md` "Nested jobs" ("the shell owner's
  durable record is authoritative over a forwarded copy") ```. Quotes
  may be separated by punctuation and the word `and`; the run ends at
  the first other word, so ordinary prose quotes later in the
  paragraph are not anchors.
- **Code (`.go`)** — the file path with the symbol appended after a
  `#`: `` `agent/internal/supervision/tree_counter.go#DefaultMaxConcurrentDelegateTurns` ``.
  That is the spelling `scripts/fuzz/run-fuzz.sh` already uses for the same
  idea. The symbol may be a func or method, a type, a package-level or
  grouped `const`/`var`, a struct field, or an interface method. The
  path may be abbreviated to the part that reads well
  (`internal/hubcore/tree.go`) as long as the suffix is findable.

Every cited source path must resolve, every `#symbol` must be declared,
and every bare `:NNN` anchor must resolve against the path before it and
stay inside that file; `make lint-repo-audit` fails on a citation that
breaks any of these. Every quoted anchor must also appear in the doc it
names. No check holds that one, so a renamed heading is caught in review
instead of leaving a citation that points at nothing.

Cite Go code with a symbol anchor (`#Symbol` after the path), never with
a line number — a line number is invalidated silently by any edit above
it. (The one-shot migration tool that swept the corpus onto symbol
anchors is retired; see git history for `scenario-cite-migrate.sh`.)

## How to run

Start at the repository root. Follow the [setup checklist](../../docs/developing-evener/agentic-testing.md#setup-checklist)
for a disposable hub, a private home, and a free port. Read the
hub token from `$HOME/.local/state/evener/auth-token` in that home.
Keep it out of reports. Check the endpoint and boot ID before
sending credentials.

Use [AppWire](../../docs/developing-evener/agentic-testing.md#driving-appwire-directly-the-browser-free-lever)
for session control. Use a [test browser](../../docs/developing-evener/agentic-testing.md#driving-the-web-ui)
for visible behavior. Record which actions you verified and which
require a different environment or permission. Follow the fixture's
[cleanup instructions](../../docs/developing-evener/agentic-testing.md#cleanup-recipe)
after success or failure.

## Filing failures

Record the scenario path, build, preconditions, steps, expected
result, and observation. Remove private data. Reproduce on the
target revision and follow the [repository rules](../../AGENTS.md)
for reporting a verified defect. Check for duplicates first.
