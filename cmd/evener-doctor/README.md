# evener doctor

Read-only forensic inspector for evener sessions, jobs, watches, and the session
tree. It reads settled on-disk state (`transcript.jsonl`, `api.jsonl`, `meta.json`,
`jobs.jsonl`, `mutations/<sid>.json`) through the same folds and types the evener
runtime uses, so a schema change either flows through automatically or fails to
compile — the numbers it reports are the runtime's numbers, never hand-parsed.
The client-mutation store is the one exception, and it is a deliberate one: the
runtime's snapshot types are unexported, so `mutations` mirrors the persisted
shape and refuses anything it does not recognize rather than reporting a journal
it could not fully decode.

The same data plane is exposed in-process to agent sessions as the
`doctor_evener` tool (registered read-only; state root defaults to the
session's own), so the bundled doctoring-evener skill never needs to shell
out to this CLI. The CLI remains the human and script interface.

This is the home of evener's session/transcript diagnostics. The terminal-bench eval
scripts that used to live in `tools/` were removed (they only served the benchmark);
the one capability worth keeping — API-call analysis — became the `apilog`
subcommand here.

Build: `go build ./cmd/evener` and run `evener doctor`, or use
`go run ./cmd/evener doctor` directly from a checkout.
and the diagnose→findings workflow live in the bundled `doctoring-evener` skill;
design rationale is in `docs/superpowers/specs/2026-06-19-evener-doctor-unified-design.md`
and `…/2026-06-20-evener-doctor-apilog-design.md`.

## Subcommands (the tools)

Every session-scoped subcommand takes a session selector first: `local:<id>`,
`proj:<project-id>:<id>`, or a bare `<id>` (searched across buckets). The
state-root sweeps (`turnids`), the compiled `lifecycle` table, and `harnesses`
take no selector. Common flags: `--state-dir <path>` (state root; default
`EVENER_STATE_DIR` → `XDG_STATE_HOME` → `~/.local/state`) and `--json`. Run
`evener doctor <subcommand> -h` for the full flag list.

| Tool | What it does | Key flags |
|---|---|---|
| `locate <sel>` | Resolve a selector to its on-disk transcript / canonical API log / meta / jobs / client-mutation paths and bucket. A bare `<id>` found in more than one bucket is reported as ambiguous, naming every bucket it appears in. | — |
| `transcript <sel>` | Render a session's logical turns; answer "how many real `X` calls?" structurally (calls vs. textual mentions) or compute per-session health metrics (`--health`), skipping compaction replay-tail copies (`OriginalOrdinal`) so folded turns are counted once. Turn text and tool-result previews render capped at 200 bytes, and that cap is what hides a repetition loop *inside* one response (a salvaged partial response carries its repeated calls as turn text, so no tool-call metric counts them); `--full-text` lifts the cap entirely and `--text-max N` raises it. | `--count <tool>`, `--health`, `--format outline\|markdown`, `--range last:N\|start:N\|A-B`, `--text-max N`, `--full-text` |
| `apilog <sel>` | Canonical provider-attempt diagnostics: identity, grouping, finality, settlement state, tokens/latency, empty responses, errors, cache spikes, and whole-session token spend. Reads `sessions/<sid>.api.jsonl` through the shared API-log codec. `--validate` instead runs a whole-history structural-integrity scan: strictly decode every record from offset zero through clean EOF and report every corrupt/malformed/oversized/unsupported record with its offset (explicit diagnostics, proportional to file size — not run at logger open). `--health` instead prints a one-line API-health verdict: attempts, recorded-empty count, retry-storm groups (3+ attempts), unsettled groups, and error counts by class (quota/permanent/retryable). | `--empty`, `--errors`, `--cache-spikes [--threshold N]`, `--summary`, `--validate`, `--health` |
| `jobs <sel>` | Every job the session ran, folded from `jobs.jsonl`: status, reason, exit code, output bytes, start/end times, and the delegate/transcript/parent links to pivot on. A damaged journal does not always suppress the report: `job_journal_torn_tail` (an unterminated trailing event was ignored) and `job_journal_incomplete_lifecycle` (a structural gap in the recorded history) are listed under diagnostics alongside the rows it can still fold, so treat those rows as best-effort. A malformed record or a line over the scan cap is not recoverable: the command exits with the scan error and prints no report. | `--job <id>` |
| `mutations <sel>` | Did the user's input reach the daemon? Renders `mutations/<sid>.json`: the journal of every client mutation the daemon accepted **and** every one it rejected (method / operation state / execution state / stable turn / rejection), the durable input queue, pending executions, accepted turns, and queue revision. Lifetime retention keeps every recorded receipt (it cannot recover entries already dropped by older versions); absence means no durable receipt was found, because the request never arrived, failed before its first durable write, or left the journal under an older version. | — |
| `watches <sel>` | Watch/delivery inspector: distinct deliveries (collapsing coalescing), provenance, lifecycle, the self-loop verdict, and the **target job's state** joined from the same `jobs.jsonl` (a target that died with no output could never match its condition). | `--watch <id>`, `--self-loops` |
| `tree <sel>` | Parent ↔ delegate/observer session tree across buckets. | `--depth N`, `--observers` |
| `turnids` | State-root sweep (no selector): which sessions persisted a reserved turn id inside the transcript's entry-index namespace (`turn_<digits>` rather than `turn_m<digits>`), so a reseed publishes one id for two turns. Names each session, the offending ids, the entries under them, and the turn kinds; a transcript it cannot decode is listed separately as unanswered rather than counted clean. | — |
| `lifecycle` | The product's declared state machines (no selector, no state root): every state with its class, terminality and resting polarity, the initial state, and the legal transitions. Reads the same declaration the daemon and the generated client catalog use, so an agent can ask what state means and what may follow it without guessing from a transcript. | `--json` |
| `harnesses` | ACP harness launch readiness for the host state root (no selector, no `--state-dir`: `EVENER_STATE_DIR` never moves it). For every profile: registered, launchable (installed and not launch-blocked), what Evener resolved (connector, agent path, shadowed candidates, what is missing), and the latest recorded launch failure. `shell_differs` marks a failure recorded under a different connector, agent path or `PATH` than this shell resolves, so the failure may not reproduce here. A damaged failure record shows as `record_error` and the other profiles still report. Exits 1 when any registered profile is not launchable or the registry cannot be read (reported with that file's path and the reason); a recorded failure alone never changes the exit code. The `doctor_evener` tool returns the same report, each failure keeping its class and `next_step`, without stderr, peer errors, Evener's `error` text, `PATH`, account or env names. | `--harness <id>`, `--json` (snake_case keys: `root`, `profiles[].id`, `registered`, `launchable`, `resolution`, `last_failure`, `record_error`, `shell_differs`) |

## Examples

```sh
evener doctor locate local:01KV8MVQ7BZHX0EN8D7ZH5QDE4
evener doctor transcript <id> --count delegate_send       # real invocations, not mentions
evener doctor transcript <id> --range last:1 --full-text  # the whole turn text — is this one response repeating itself?
evener doctor apilog <id> --summary                       # token spend + empties + errors at a glance
evener doctor apilog <id> --cache-spikes --threshold 40000
evener doctor apilog <id> --validate                      # whole-history integrity scan; nonzero exit if any record is bad
evener doctor jobs <id>                                   # what jobs has this session run, and how did each end
evener doctor jobs <id> --job job_01KV8MVQ7BZHX0EN8D7ZH5   # what state is this one job in
evener doctor mutations <id>                              # did the user's message reach the daemon at all?
evener doctor watches <id> --self-loops
evener doctor turnids                                     # which sessions carry a reserved turn id that collides with an entry's position
evener doctor tree <id> --observers
evener doctor lifecycle --json                            # states, classes, terminality and legal transitions for every machine
evener doctor harnesses --harness codex                  # is codex launchable, and why did its last launch fail
```
