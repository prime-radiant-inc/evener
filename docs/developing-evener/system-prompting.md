# System prompting and tool surface design

This guide defines how Evener designs, structures, gates, discloses, and tests its model-facing surfaces: the system prompt ([`agent/prompts/system.md.tmpl`](../../agent/prompts/system.md.tmpl)), tool schemas ([`agent/internal/tool/definitions.go`](../../agent/internal/tool/definitions.go) and [`agent/internal/tool/registry.go`](../../agent/internal/tool/registry.go)), bundled skills (`internal/bundled/skills/`), and runtime notifications. For product guarantees, see [the product guide](../product/README.md); for the deterministic test policy, see [testing.md](testing.md).

## Architecture at a glance

Evener separates **launch-time static context** from **runtime incremental updates** so provider prompt prefix caches stay hot across turns while rare workflows load only when triggered.

```mermaid
flowchart LR
  Launch[Launch prompt and provider-visible req.Tools] --> Cache[Byte-identical KV-cache prefix across turns]
  Cache --> Tail[Append-only conversation tail]
  Env[envctx diffs] --> Tail
  Notif[Event-triggered system-notification and job-notification] --> Tail
  Results[Concise lifecycle and paging instructions in tool results] --> Tail
  Skills[On-demand bundled skills via use_skill] --> Tail
  Replay[Full assistant reasoning replay] --> Tail
```

At session startup, [`agent/session_prompts.go`](../../agent/session_prompts.go) renders [`agent/prompts/system.md.tmpl`](../../agent/prompts/system.md.tmpl) once from live capabilities and freezes it (`systemPromptFrozen`). `rebuildToolDefsCache` in [`agent/session_tool_definitions.go`](../../agent/session_tool_definitions.go) builds one cached wire `req.Tools` list (`cachedToolDefs`) carrying full schemas for preloaded tools and minimal projected open-object stubs for deferred tools, preserving provider-specific tool selection (such as advertising only the active profile's `apply_patch` or `edit_file` while keeping both registered for model switching) so `req.Tools` stays unchanged across schema discovery and disclosure rounds. Runtime changes, concise lifecycle and paging instructions (such as `formatShellResult` in [`agent/session_tools_shell.go`](../../agent/session_tools_shell.go)), job completions, and loaded skills append to the conversation tail, preserving the prefix cache.

## Identity and original prose

Evener is a peer collaborator working with human partners to achieve outcomes. Frame prompts, tool descriptions, and bundled skills directly in that voice (for example, `"You are evener. You collaborate with your human partner to achieve outcomes..."`). Avoid framing Evener as an "assistant" that "helps users".

Every word in [`agent/prompts/system.md.tmpl`](../../agent/prompts/system.md.tmpl), tool definitions, and bundled skills must be original Evener prose written in Evener's own voice. External harnesses can serve as diagnostic controls during evaluation, yet zero wording, phrasing, or structure from external harnesses may enter Evener source files.

Write model-facing prose in the exact clear, grammatical English that Evener expects the model to produce: active voice, concrete verbs, complete sentences, and intact behavioral qualifiers. Compressing prompts into telegraphic shorthand, semicolon pileups, or symbol soup degrades model clarity and risks inverting safety or lifecycle qualifiers. Trim redundant examples and throat-clearing while keeping every surviving sentence readable on its own.

## Voice, structure, and framing

Empirical prompt testing across reasoning models shows six durable rules for how wording shapes reasoning effort, tool accuracy, and turn discipline.

| Dimension | Avoid | Evener standard |
| --- | --- | --- |
| Voice | Imperative command checklists (`"Be concise."`, `"Automate work."`) | Descriptive persona and ethos statements (`"You are direct, concise, and grounded in what you checked."`, `"You believe automation is always better than doing work by hand."`) |
| Structure | Multi-clause prose walls and nested essays prescribing serialized loops | Short, single-clause atomic bullets that encourage fast inspect-and-verify cycles |
| Opening | Abstract meta-directives (`"Think first."`) or coding-only chore lists | Collaborative outcomes and direct agency (`"You collaborate with your human partner to achieve outcomes, doing the work directly with your own judgment and pushing back when something is wrong."`) |
| Framing | Negative checklists and forbidden-behavior lists | Positive statements of what Evener does, avoiding the pink-elephant effect |
| Scope | Task-specific hints or narrow benchmark workarounds | Timeless working principles that hold across coding, research, ops, and analysis |
| Markup | Decorative `<rules>` wrappers or a duplicated `<tools>` catalog | Plain Markdown headings and bullets, leaving tool schemas solely in the API `tools` array |

### Descriptive ethos outperforms imperative checklists

Descriptive identity statements (*"You are concise and grounded in what you ran"*, *"You believe automation is always better than doing work by hand"*) consistently outperform imperative command checklists (*"Be concise"*, *"Automate work"*) on reasoning models. Imperative checklists push models into defensive self-checking and long upfront deliberation; descriptive statements guide behavior with less wasted reasoning while preserving task accuracy.

### Atomic bullets outperform dense prose walls

Short, single-clause bullets outperform dense multi-clause paragraphs and nested multi-heading essays. Packing three or four prescriptions into a single sentence, or scripting rigid multi-hypothesis serialized loops, causes reasoning models to compose upfront essays ahead of inspecting the workspace. Atomic statements keep models moving through short inspect-edit-verify cycles.

### Lead with collaborative outcomes and direct agency

Open the system prompt with collaborative outcomes and independent judgment rather than abstract meta-directives (*"Think first"*) or coding-only chore lists (*"by inspecting files, writing and editing code, and running commands directly"*). Evener works across coding, research, writing, operations, and analysis; opening with direct agency toward outcomes keeps models action-oriented without narrowing the persona to software tasks.

### Positive framing and the pink-elephant effect

State what Evener does directly, leaving out negative shopping lists of forbidden behaviors. Naming an unwanted behavior activates the exact behavior it tries to suppress. Telling a model *"instead of trying to work it out in your head"* primes mental simulation; stating *"Write a quick script to compute or verify results"* directs the model straight to execution. Keep guidance compact and omit rules that tool schemas already enforce.

### Bound verification with an explicit single-pass stop

Verification phrasing sits on a sharp two-sided trade-off across model families:

- **Too soft loses passes:** Replacing concrete requirement checking and retry-on-failure with vague phrases (*"as soon as the work is done"*, *"when one stalls"*) leads models to stop with unchecked requirements or drift into unstructured extra work.
- **Unbounded strength triggers test marathons:** Adding open-ended phrases such as *"verify every stated requirement and edge case"* or unbounded *"prove that every stated requirement has been satisfied"* raises pass rates on missed-requirement tasks, yet on open-ended tasks without a pre-existing verifier suite it drives multi-script post-pass testing loops that multiply input tokens, output tokens, and tool calls severalfold.
- **Pair completeness with a pass-and-stop boundary:** State the requirement bar, perseverance on failure without weakening checks, and a clear pass-and-stop boundary in one crisp bullet: check every stated requirement against the real outcome; when a check fails, fix it or try a different approach and re-run the affected checks without weakening them; as soon as every stated requirement passes, stop verifying and deliver the answer. That pairing preserves pass rates while preventing post-pass over-testing across models.

### Keep automation, batching, questions, and safety crisp and specific

- **Keep parallel batching general, and do not split shell automation with a dedicated-tool caveat:** State batching in plain outcome terms (*"batch all the tool calls you can safely parallelize into one turn"*). Do not insert a *"using dedicated file and search tools when they fit"* caveat inside the automation and shell-one-liner bullet: controlled ablations show that caveat adds tool-selection friction across models, inflating output tokens and triggering dozens of sequential file and search calls where a single command or batched probe suffices.
- **Name missing-value asking explicitly:** Generic phrases such as *"batch consequential questions"* miss routine cases where only the human partner knows specific values (a new environment's region or port, a renamed entity, or scope), tempting models to copy values from neighboring files. State directly that Evener checks what it can first and asks via `ask_user` rather than guessing missing values or scope only the partner knows.
- **Name retention and policy checks on destructive actions:** Concise safety lines should explicitly pair exact-path scoping with checking retention or policy notes first, so models preserve compliance or archival files when cleaning directories.

### General working principles only

Every behavioral rule in [`agent/prompts/system.md.tmpl`](../../agent/prompts/system.md.tmpl) must read naturally as timeless working guidance to someone who has never seen a particular evaluation task. Principles such as *"Automation is always better than doing work by hand"* and *"concise shell one-liners to avoid back and forth"* belong in every session. Narrow benchmark workarounds, task-tailored library hints, and eval-specific shortcuts stay out of the prompt.

### Clean markup without duplicated tool schemas

Omit decorative XML wrappers around prose rules (such as `<rules>`). Never mirror the API `tools` schema array with a redundant `<tools>` block in the system prompt; the API tool definitions are the sole authoritative catalog of callable tools and arguments. Reserve pseudo-XML tags (`<environment>`, `<environment_context>`, `<skill-catalog>`, `<available_agents>`, `<system-notification>`, `<job-notification>`) strictly for structured runtime payloads whose boundaries Evener parses or updates incrementally.

## Prompt content versus prompt length

Prompt content and framing drive per-turn reasoning and output-token inflation far more strongly than raw byte length alone. Padding a lean, descriptive prompt with neutral reference text adds minimal extra reasoning, whereas imperative, prescriptive, or multi-clause wording inflates reasoning even at identical byte length. Reducing overthinking therefore starts with rewriting framing and structure alongside trimming dead copy.

Static Turn-1 size still matters because it multiplies linearly across every turn in a session. Every byte in the launch system prompt and wire `req.Tools` rides along on every round, adding prefill latency, cache-write cost, context-window pressure, and total input tokens across long runs. Every kilobyte of Turn-1 prompt text and tool schema must earn its keep across ordinary sessions; specialized workflows belong in on-demand disclosures.

Treat defensive prompt additions proposed during code review as unverified hypotheses. Never accept unmeasured defensive checklist bullets, scratch or backup admonishments, or ungated metadata sections into [`agent/prompts/system.md.tmpl`](../../agent/prompts/system.md.tmpl) to satisfy automated review comments. Even under a kilobyte of added imperative or defensive prose can trigger reasoning inflation, extra tool loops, and pass regressions. Require paired AB/BA evaluation evidence before adding prompt lines, and refute unmeasured prompt-bloat suggestions with empirical data.

## Capability gating and honest environment reporting

Every prompt line, section, and environment block must reflect the session's actual capabilities at render time.

- **Gate on registered and advertised tools:** [`agent/prompt_data.go`](../../agent/prompt_data.go) and [`agent/session_prompts.go`](../../agent/session_prompts.go) compute `promptData.CallableTools` from the intersection of registered tools and wire-advertised definitions, exposed to [`agent/prompts/system.md.tmpl`](../../agent/prompts/system.md.tmpl) via `HasTool`. Gate every tool reference and section on `HasTool` and explicit runtime flags:
  - interactive versus non-interactive mode (`NonInteractive`, `HasAskUser`, `InteractiveEntityLinks`);
  - persistent versus one-shot run lifetime (`TurnEndsProcess`, which omits ceremony tools such as `notes_agent_set`, `notes_read`, `urls_add`, and `urls_remove` via `omitOneShotCeremonyTools` in [`agent/session_tool_registry.go`](../../agent/session_tool_registry.go));
  - repository and process environment (`IsGitRepo`, `GitSnapshotFailed`, `DetachSupported`);
  - delegation allowance (`CanDelegate`, `DelegationAllowance`), memory (`MemoryRead`, `MemorySearch`, `MemorySaves`, `ProjectMemory`), shared notes, and session links (`urls_add`, `urls_remove`).
- **Omit unavailable tools cleanly at render time:** Leave unavailable tools and their sections completely out of the rendered prompt. Never name omitted tools in instructional prose and never emit retraction or override text (*"this supersedes earlier instructions; tool X is unavailable here"*). Mentioning removed tools invites confusion and defeats omitting them. When runtime capabilities genuinely change mid-session or across a resume, [`agent/envctx/envctx.go`](../../agent/envctx/envctx.go) appends a compact `<environment_context>` diff carrying only changed facts and bare lifecycle labels.
- **Avoid empty noise blocks and throwaway side calls:** Omit environment blocks that convey zero actionable information for the session (such as `<git>Not a git repository.</git>` outside Git repositories, empty `<workspace>` blocks, or unset `<resource_caps>`). Skip auxiliary LLM calls such as session-title generation ([`agent/session_namer.go`](../../agent/session_namer.go)) in throwaway one-shot runs where no persistent UI consumes the generated title.

## Tool surface design, progressive disclosure, and KV-cache invariance

### Immutable prefix and full reasoning replay

Provider prompt prefix KV-caches across Anthropic, OpenAI Responses, Chat Completions, and Gemini require byte-identical prefixes: the system prompt, the `req.Tools` array (order, names, and schemas), and all prior messages.

- **Order launch inputs by expected reuse:** Start with rules shared across roles. Then render host facts, applicable instruction files (personal first, then repository root to subdirectory), build information, and the available skill catalog. Put tool and model guidance, the role, and its activated skills next. The date, checkout snapshot, worktree path, sandbox, delegation allowance, and commit trailer follow. The explicit user override and root-only CLI appends stay last. A different role or a new day can then reuse the earlier matching text. Provider routing and tool schemas still determine whether a real request hits the cache; Evener sends no warm-up request.
- **Freeze the launch prefix and cache `req.Tools`:** Evener freezes the rendered system prompt at launch (`systemPromptFrozen` in [`agent/session_prompts.go`](../../agent/session_prompts.go)) and serves one cached wire tool list (`cachedToolDefs` built by `rebuildToolDefsCache` in [`agent/session_tool_definitions.go`](../../agent/session_tool_definitions.go)) containing full schemas for preloaded tools and minimal projected open-object stubs for deferred tools. Schema discovery and disclosure leave that list byte-identical across rounds; only genuine session-capability changes rebuild it. Avoid mutating `req.Tools` mid-session to swap deferred schemas in or out, because mid-session tool-array mutations bust the prompt prefix cache and convert cheap cached reads into expensive uncached prefills.
- **Never elide or prune earlier reasoning replay:** Preserve full assistant reasoning history across all wire adapters (`llm/providers/anthropic/`, `llm/providers/responses/`, `llm/providers/chatcompletions/`, and `llm/providers/google/`). Dropping or window-pruning earlier reasoning blocks invalidates the prompt prefix KV-cache and breaks continuity on reasoning models. Achieve input-token reductions by cutting static Turn-1 prompt weight, schema size, tool-result boilerplate, and unnecessary rounds while leaving history intact.

The offline prompt evaluator captures only built-in guidance before `<environment>`. It skips the whole `<launch-context>` block, including instruction files, even when a file quotes an environment marker.

### Preloaded and deferred tool surface

`rebuildToolDefsCache` in [`agent/session_tool_definitions.go`](../../agent/session_tool_definitions.go) keeps the wire tool list stable across schema discovery and disclosure while shrinking Turn-1 schema overhead by splitting permitted built-in tools into **preloaded** (full schema at Turn 1) and **deferred** (minimal open-object stub callable directly by name, backed by `tool_search`). The cache rebuilds only when the session's advertised capabilities genuinely change (such as activating a goal in [`agent/session_goal.go`](../../agent/session_goal.go) to expose `update_goal`, or switching models):

| Group (defaults) | Membership | Wire representation in `req.Tools` | Discovery mechanism |
| --- | --- | --- | --- |
| **Preloaded (upfront)** | Core file, search, and shell tools (preserving provider-specific `apply_patch` or `edit_file` selection), planning and delegation launch tools (`task_list`, `delegate`), `use_skill`, `web_fetch`, result reporting, non-built-in tools (MCP, plugin, custom), `tool_search` (when any deferred tools exist), configured `PreloadTools` (`--preload-tool` / `preload_tools`), `urls_*` and (when memory is enabled) `memory_*` in interactive root sessions, and role-based preloads (`job_*` and `read_transcript` in Manager and parent-observer sessions, plus `delegate_send` and `model_list` in Manager sessions) | Full JSON schema and concise description | Directly visible at Turn 1 |
| **Deferred (ordinary sessions)** | Secondary or schema-heavy built-in tools permitted by session policy when not preloaded by role or config (`delegate_send`, `job_*`, `manage_worktree`, `read_transcript`, `find_session_transcripts`, `doctor_evener`, `compact_context`, `model_list`, `notes_*`, plus `urls_*` and `memory_*` in non-interactive sessions and `memory_*` in delegates) | Empty-description open-object stub that exposes top-level property names with minimal `type`, `enum`, and `items` shape and marks only full-schema required keys as required, callable directly by name | Compact read-only `tool_search` lookup, reactive event-triggered schema disclosure in tail notifications, and one-time live-schema self-disclosure on invalid arguments |

Five design invariants govern the deferred tool surface:

1. **Keep planning and delegation launch preloaded:** Place core planning and delegation launch tools (`task_list`, `delegate`) in the preloaded set with compact schemas alongside file, search, shell, `use_skill`, `web_fetch`, and result reporting. Keep `delegate_send` deferred in ordinary sessions and disclose its full schema reactively in the tail notification the moment `delegate` starts a child (Manager sessions preload `delegate_send` upfront). Multi-step work avoids stub-guessing and suppressed delegation while follow-up and rare tools stay off Turn 1 until needed.
2. **Additive preloading respects policy ceilings:** Configurable `PreloadTools` (`--preload-tool` / `preload_tools` in [`agent/session_config.go`](../../agent/session_config.go)) promotes permitted deferred tools to preloaded for workflows that invoke them heavily. Preloading stays strictly inside the session's policy and denied tool ceilings; it never makes a denied or excluded tool callable.
3. **Direct open-object stubs beat wrapper indirection:** Keeping every deferred tool in `req.Tools` under its own name lets the model call the tool directly without `call_tool` wrapper keys. Direct calls avoid double-encoded JSON errors, keep transcripts and UI rows legible, and keep `req.Tools` byte-identical across schema discovery and disclosure rounds (rebuilding only on genuine capability changes).
4. **Minimal empty-description stubs prevent blind bypass calls:** Deferred stubs carry empty descriptions on purpose. Putting a short summary on a deferred stub tempts models to guess parameters and skip `tool_search`; instead, the stub projects every top-level property name with its minimal type, enum, and item shape while keeping descriptions, constraints, and nested requirements in the full schema. Optional arguments such as `urls_add.label` stay visible and optional through `required` tracking, so first calls can pass them directly, while `tool_search` and one-time live-schema self-disclosure recover calls that need the full schema.
5. **Disclose deferred schemas when needed:** A matching skill, background job, delegate launch, or output artifact can deliver a deferred tool's full schema in a tail notification without changing `req.Tools`. [Disclosure](../../agent/session_tools_deferred.go) compares the exact wired definition with its latest retained delivery or pending notice. A fold that keeps the carrier keeps its delivery evidence; a fold or output cut that loses it lets the next matching trigger retry. A clipped terminal inbox counts an item only if the complete item survives at its original location in a genuine notice. A quotation elsewhere in the inbox cannot count. Explicit `tool_search` still returns the requested definitions, and a complete lookup satisfies argument recovery in the same tool batch.

### Preserve delegation discoverability

Hiding delegation completely suppresses delegation on multi-part work, even when parallel subagents would finish faster and cleaner. Whenever `delegate` is available in the session, retain a compact Turn-1 delegation cue:

- a single-sentence cue stating when to delegate;
- a compact `<available_agents>` roster (role names, brief descriptions, and default task summaries, with authoritative per-role distinguishing capability summaries computed dynamically from the live registry in [`agent/session_tool_definitions.go`](../../agent/session_tool_definitions.go) so the frozen launch prompt and live `delegate` schema never disagree);
- a one-line `delegate` usage hint.

When delegation is unavailable (`CanDelegate == false` or `delegate` unregistered), omit all delegation prose and `<available_agents>` completely.

### Just-in-time disclosures and bundled skills

Move specialized, multi-step lifecycle playbooks out of [`agent/prompts/system.md.tmpl`](../../agent/prompts/system.md.tmpl) into bundled skills loaded on demand via `use_skill`:

- [`running-jobs`](../../internal/bundled/skills/running-jobs/SKILL.md): delegating work, running background or detached jobs, and setting job watches.
- [`using-worktrees`](../../internal/bundled/skills/using-worktrees/SKILL.md): creating or retiring git worktrees, isolating parallel writers, and merging branches locally (see also [worktrees.md](worktrees.md)).
- [`reading-transcripts`](../../internal/bundled/skills/reading-transcripts/SKILL.md): auditing prior sessions, recovering compacted context, reading missing delegate reports, and paging retained job or artifact output.

Follow two strict rules for bundled skills and runtime disclosures:

- **Skill frontmatter states strictly when to read the skill:** Every `SKILL.md` `description` field states only the triggering situations (`"Use when ..."`), and nothing else. Summarizing rules or procedures in `<skill-catalog>` wastes Turn-1 tokens on every session and tempts models to act on the catalog blurb without loading the skill. Keep skill bodies free of parameter rules already documented in tool schemas.
- **Unify reactive guides with native skill activation (`auto_disclosure`):** Post-tool processing in [`agent/session_guide_disclosures.go`](../../agent/session_guide_disclosures.go) evaluates native bundled-guide activation (`auto_disclosure`) and deferred-tool `<system-notification>` schema notices ([`agent/system_notification.go`](../../agent/system_notification.go)) as independent outcomes. Calling `manage_worktree` activates `using-worktrees` on its own without emitting a schema notice, whereas background jobs, delegates, and truncated outputs activate their matching bundled guide and independently disclose deferred tool schemas when their schema triggers fire. Native activation costs zero Turn-1 tokens, preserves the prefix KV-cache, deduplicates against explicit `use_skill` calls, and survives context compaction cleanly.

### Required `intent` parameters

[`agent/internal/tool/registry.go`](../../agent/internal/tool/registry.go) injects a required `intent` parameter (`toolIntentDescription`) onto tool schemas, asking for a brief verb-first gerund stating the hypothesis and desired outcome. Kept to a single concise sentence, `intent` acts as a lightweight per-call reasoning anchor that improves tool discipline and reduces tool errors. Removing `intent` degrades call quality, while expanding its description bloats every tool schema on Turn 1.

## Actionable tool results and auto-backgrounding

Runtime tool results teach the model how Evener's machinery works at the exact moment it matters. Balance routine brevity with explicit transition clarity:

- **Split I/O caps by tool semantics:** Keep `read_file` generous (`2000` lines or `48 KB` by default) so large-codebase inspection finishes in few reads, while keeping inline `run_shell_command` output tight (`6 KB` or `120` lines, backed by compact artifact-paging hints) so noisy command output never floods context.
- **Keep normal footers terse:** Ordinary foreground shell completions and file reads carry minimal footers (such as `[exit 0]` or a short pagination cue) so repetitive boilerplate stays out of the growing conversation history.
- **Keep `communicate` turn-boundary semantics explicit:** State directly in the `communicate` schema that `send_and_end_turn` ends the turn and `send_and_continue` keeps working. Explicit turn-ending semantics prevent models from invoking the default mode mid-task and exiting prematurely.
- **Make rare state transitions explicit:** Spend extra prose on infrequent transitions where misunderstanding causes polling loops, duplicate launches, or killed work.

Auto-backgrounding a long foreground shell command is the canonical example. Running builds and tests in the foreground by default avoids spurious background jobs, while Evener's 120-second foreground wait (`DefaultCommandTimeoutMS` in [`agent/session_config.go`](../../agent/session_config.go)) promotes genuinely long commands automatically. Raising foreground timeouts blindly traps wedged or interactive commands for minutes without feedback, while unexplained promotions cause models to mistake a healthy build or computation for a hang.

When a foreground shell command promotes to a background job, the tool result rendered by `formatShellResult` in [`agent/session_tools_shell.go`](../../agent/session_tools_shell.go) must make three facts unmistakable:

1. **The command is still running:** State the `job_...` ID, explain that the foreground wait ended while the process continues, and note that empty or quiet output commonly reflects normal stdout or pipe buffering from an active process.
2. **How completion surfaces:** Explain that completion wakes the session automatically through `<job-notification>` ([`agent/job_notify.go`](../../agent/job_notify.go)), carrying exit status, a bounded head+tail or retained output excerpt, and the `job:<job_id>` `transcript_ref` for paging full output via `read_transcript`.
3. **The exact wait sequence:** Spell out how to wait cleanly once no independent work remains:
   - In **persistent sessions**, yield quietly with `communicate` (`next="log_quietly_and_end_turn"`, brief wait note).
   - In **one-shot (`TurnEndsProcess`) runs**, attach `job_watch` first (for example `progress_interval_ms` of a few minutes or `output_match`) so the background job survives turn end, then yield quietly with `communicate` (`next="log_quietly_and_end_turn"`). Avoid calling `sleep`, polling `job_status`, or stopping a healthy buffered job.

## Testing and evaluating prompt changes

Prompt and tool-surface changes pass through three tiers of verification, from millisecond deterministic unit tests to full end-to-end container benchmarks.

### 1. Structural unit tests, never copy oracles

Follow [Prompt Prose Is Not a Test Oracle](testing.md#prompt-prose-is-not-a-test-oracle) and [Copy Is Not a Test Oracle](testing.md#copy-is-not-a-test-oracle) in [testing.md](testing.md). Never pin prompt text with golden snapshots or assert on wording, substrings, regexes, clause order, or token counts. Review natural-language phrasing directly in the diff.

Pin structural invariants in deterministic Go tests:

- **Template inputs and branch coverage** ([`agent/system_prompt_test.go`](../../agent/system_prompt_test.go)): verify typed `promptData` inputs, operator-input propagation using opaque sentinels (`TestSystemPromptCarriesEachOperatorInputOnce`), and rendered session facts (`TestSystemPromptRendersTheSessionData`) across interactive, headless, one-shot, and delegate session shapes.
- **Shipped-prompt tool sweep** ([`agent/bundled_prompt_tool_mentions_test.go`](../../agent/bundled_prompt_tool_mentions_test.go)): `TestShippedPromptsOnlyNameToolsTheSessionHas` sweeps every shipped agent's assembled system prompt against its actual registered tools so ungated tool mentions fail CI immediately.
- **Cross-view capability agreement** ([`agent/oneshot_ceremony_test.go`](../../agent/oneshot_ceremony_test.go)): verify that the tool registry, wire `ToolDefinitions()`, `promptData.HasTool`, and rendered prompt sections agree on every omitted or gated capability.

```sh
go test ./agent -run 'TestShippedPromptsOnlyNameToolsTheSessionHas|TestSystemPrompt|TestOneShotOmitsCeremonyTools' -count=1
```

### 2. Zero-container prefix replay first

Before spending container or cloud evaluation cycles on a wording, framing, or reasoning-inflation hypothesis, replay recorded `.api.jsonl` Turn 1 through Turn 3 prefixes directly against the target model with controlled prompt or tool-schema mutations (for example, using `evener-overthink-probe`).

Run multiple repetitions per prefix to separate genuine signal from sampling variance. Zero-container prefix replay skips image setup and long tool execution, testing causal hypotheses on reasoning tokens, tool selection, and argument fidelity in minutes.

### 3. Paired AB/BA container evaluation and multi-model smoke checks

Validate surviving candidates end-to-end before merging:

- **Wave-interleaved paired AB/BA runs:** Pair every candidate against a control built from the same base commit, run on the same fleet and day, interleaving A/B and B/A waves to control for gateway load and time-of-day variance. Isolate individual hypotheses before stacking them so regressions stay attributable.
- **Gateway weather hygiene and concurrency caps:** Record raw API logs (`--api-log on`) for every trial and compute normalized metrics directly from raw logs. Keep concurrent evaluation streams well inside the provider gateway's rate-limit pool so retries and stream drops do not contaminate trials. Exclude pairs contaminated by rate-limit stalls or provider outages from efficiency deltas, while reporting raw pass rates, behavior timeouts, gateway timeouts, and outages side-by-side. Never hide behavior timeouts inside passed-only averages.
- **Judge efficiency by tokens and tool calls, not wall-clock seconds:** Shared provider gateways have variable latency, so wall-clock duration (`agent_s`) measures gateway jitter more than prompt efficiency. Compare arms by normalized input tokens, output tokens, and tool-call counts, keeping every comparison table on one consistent metric set across our runs and external baselines.
- **Complete normalized accounting:** Track all four efficiency and reliability dimensions together so token savings never trade away pass rate:
  - **Reliability:** raw pass rate, deterministic guard pass rate, behavior timeouts, tool-error rate, and 100% reasoning-replay continuity.
  - **Input tokens:** Turn-1 input tokens, total input tokens (uncached input plus cache read plus all cache-creation tiers), and uncached input tokens.
  - **Output tokens:** total output tokens including reasoning tokens, plus peak single-round output tokens (the primary detector of runaway reasoning spirals).
  - **Execution efficiency:** tool-call counts and token spend per trial (using timing splits only to separate gateway stall wait from local execution).
- **Multi-model, multi-suite coverage:** Test prompt and tool-schema changes across multiple model families on both short-horizon and large-repository suites, then audit session health with `evener doctor` before shipping. Single-model or short-task screens miss large-codebase pagination traps, premature surrender, and provider-specific schema friction.
- **Weak-model schema microbenchmarks:** Microbenchmark compressed tool descriptions on small and weak models alongside frontier models to catch schema ambiguity that frontier models silently paper over.

## Pre-PR review checklist

Before opening a pull request that edits [`agent/prompts/system.md.tmpl`](../../agent/prompts/system.md.tmpl), [`agent/internal/tool/definitions.go`](../../agent/internal/tool/definitions.go), `internal/bundled/skills/`, or runtime tool result text:

1. Read every changed line for original Evener collaborator prose in clear, grammatical English.
2. Confirm positive, descriptive, atomic phrasing carrying general working principles, with bounded verification and zero dedicated-tool caveats inside shell automation.
3. Verify every tool mention and section is gated on live capabilities (`HasTool` and runtime flags) and run the structural prompt tests.
4. Confirm launch-prefix and `req.Tools` immutability and full reasoning-replay preservation.
5. Verify any touched skill `description` states strictly when to read the skill.
6. Attach prefix-replay and paired AB/BA evaluation evidence for behavioral or tool-surface changes.
7. Treat defensive prompt additions suggested during code review as unverified hypotheses: reject unmeasured checklist bullets, scratch or backup admonishments, and ungated metadata sections unless paired AB/BA data backs them.
