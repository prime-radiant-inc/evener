# Code Mode

Code Mode gives an Evener session a persistent, sandboxed JavaScript workspace (`run_code`) so the agent can batch tool calls, filter large outputs before they enter chat context, run structured sub-LM queries, and orchestrate parallel subagents in deterministic code.

## When to enable Code Mode

Code Mode is especially effective when a task involves:

- **High data reduction:** Filtering large logs, test outputs, or multi-file search results in JavaScript or through `artifacts.*` before returning a compact summary to the conversation.
- **High fan-out batching:** Probing many files, endpoints, or matrix checks inside one turn instead of many sequential model round trips.
- **Stateful multi-stage workflows:** Keeping parsed data, failure ledgers, and checkpoints in top-level JavaScript bindings that survive across turns (with structured-cloneable data restored across worker replacement and context compaction).
- **Programmatic orchestration:** Combining deterministic control flow (`pipeline`, `scheduleDAG`, `checkpoint`) with schema-validated sub-LM calls (`llm.query`, `llm.map`) and worktree-isolated subagents (`agents.run`, `agents.spawn`, `agents.send`).

For small surgical edits or single interactive debugging steps, direct tools (`read_file`, `edit_file`, `apply_patch`, `shell`) remain simpler and avoid string-escaping overhead.

## Enable Code Mode

Enable Code Mode on the CLI (one-shot or `evener serve`) with the launch flags in [CLI reference](cli.md#one-shot-options):

```sh
evener --code-mode --model provider/model 'Audit every Go package for unchecked Close errors and summarize by package.'
```

| Flag | Values | Meaning |
| --- | --- | --- |
| `--code-mode` | boolean (default `false`) | Enables the `run_code` tool alongside direct tools (`hybrid` mode). |
| `--tool-mode` | `hybrid` \| `code_mode_only` \| `direct` | Controls which tools are exposed to the model. Default is `hybrid` when `--code-mode` is set; `code_mode_only` enables Code Mode automatically and routes file/shell/search work through `run_code`. |
| `--code-llm-model` | `provider/model` or bare `model` | Sets the default model for `llm.query` and `llm.map` calls inside `run_code`. |

When Code Mode is active, Evener can auto-disclose its bundled guide skills when relevant triggers fire: an executed `run_code` cell error can disclose `using-code-mode`, and recorded subagent calls can disclose `writing-code-workflows` (both can also be activated explicitly; see [Skills](skills.md#bundled-skills)).

## What runs inside `run_code`

`run_code` executes plain ES2020 async JavaScript inside a persistent QuickJS worker process (`evener _code-worker`). Top-level `await`, `return`, `const`/`let`/`var` bindings, and function definitions stay alive across turns while the worker remains warm. Structured-cloneable data bindings can survive worker replacement and context compaction, while functions and closures live only in the warm worker.

Inside a cell, the runtime exposes:

- **`tools.*`** — Session tools (`tools.read_file`, `tools.edit_file`, `tools.apply_patch`, `tools.write_file`, `tools.shell`, `tools.grep`, `tools.glob`, `tools.list_dir`, `tools.task_list`, `tools.web_fetch`, plus MCP tools discovered via `tools.search()` / `tools.list()` / `tools.describe()`).
- **Confined Node built-ins** — `fs`/`fs.promises`, `path`, `Buffer`, and `process`, mediated by the session's workspace confinement and selected sandbox.
- **`artifacts.*`** — Inspect retained large tool outputs (`artifact:<id>`, `job:<id>`, `call:<id>`, `"last"`) via `stat`, `read`, `lines`, and `search` without pasting megabytes into conversation history.
- **`llm.query` / `llm.map`** — Zero-tool sub-LM calls with optional JSON Schema validation, concurrency limits, and `on_error: "collect"`.
- **`agents.run` / `agents.spawn` / `agents.send`** — Cell-owned subagent orchestration (for example read-only `explorer` audits and `isolation: "worktree"` parallel writers).
- **Workflow helpers** — `pipeline`, `scheduleDAG`, `parallel`, `checkpoint`, `store`/`load`, `phase`, `lines`, `grepLines`, `chunks`, and `workspace.budget()`.

In interactive sessions with [HTML previews](html-previews.md), the agent can prepare HTML files inside `run_code` and publish them with a direct `display_html` call so each preview has its own recorded snapshot.

## Reading Code Mode in the transcript

In the browser workspace, each `run_code` invocation renders as a structured code cell with a collapsible **`CODE_CALLS`** drawer showing the nested host tool calls, sub-LM queries, and subagent runs executed inside that cell, along with timings, status, and any launched handles. On iPhone, `run_code` appears through the generic tool evidence view.

## Security and isolation

The `_code-worker` JavaScript process runs in its own zero-filesystem, zero-network OS sandbox (`bwrap` on Linux, `sandbox-exec` on macOS) whenever an OS sandbox backend is available, falling back to scrubbed-environment execution otherwise. Every `tools.*` and confined `fs` call is relayed back to the Evener session host and remains governed by the session's selected [sandbox policy](sandboxing.md), workspace boundaries, and hooks (including `PostToolBatch` `nested_calls` reporting).
