# Code Mode

Code Mode lets the agent write JavaScript that calls its tools, so it can search many files or digest huge logs and bring back only the result. Turn it on for large audits, noisy output or many parallel subagents.

## Enable Code Mode

Pass `--code-mode` to `evener` or `evener serve`:

```sh
evener --code-mode --model provider/model 'Audit every Go package for unchecked Close errors and summarize by package.'
```

The agent gets a `run_code` tool alongside its usual tools. **New session** in the browser has no Code Mode setting.

| Flag | Values | Meaning |
| --- | --- | --- |
| `--code-mode` | boolean, default `false` | Adds `run_code` next to the direct tools |
| `--tool-mode` | `hybrid`, `code_mode_only`, `direct` | Which tools the model sees. `hybrid` is the default; `code_mode_only` turns on Code Mode and routes file, shell and search work through `run_code` |
| `--code-llm-model` | `provider/model` or `model` | Default model for `llm.query` and `llm.map` |

## When it helps

- **Filtering:** cut large logs, test output or search results down before they enter the conversation.
- **Batching:** probe many files or checks in one turn.
- **Multi-stage work:** keep parsed data and checkpoints across turns.
- **Orchestration:** run subagents and sub-model queries under ordinary program control.

For a small edit or one-off debugging step, direct tools are simpler.

## What runs inside `run_code`

`run_code` runs ES2020 async JavaScript. Top-level `await` and `return` work, and variables and functions stay available across turns while the worker process stays up. Data that can be structured-cloned can also survive a worker restart or context compaction; functions and closures do not.

Inside a cell, the runtime exposes:

- **`tools.*`**: session tools (`tools.read_file`, `tools.edit_file`, `tools.apply_patch`, `tools.write_file`, `tools.shell`, `tools.grep`, `tools.glob`, `tools.list_dir`, `tools.task_list`, `tools.web_fetch`, plus MCP tools discovered via `tools.search()` / `tools.list()` / `tools.describe()`).
- **Confined Node built-ins**: `fs`/`fs.promises`, `path`, `Buffer`, and `process`, limited by the session's workspace confinement and selected sandbox.
- **`artifacts.*`**: inspect large tool outputs that were kept (`artifact:<id>`, `job:<id>`, `call:<id>`, `"last"`) via `stat`, `read`, `lines`, and `search` without pasting megabytes into conversation history.
- **`llm.query` / `llm.map`**: sub-model calls without tools, with optional JSON Schema validation, concurrency limits, and `on_error: "collect"`.
- **`agents.run` / `agents.spawn` / `agents.send`**: subagents owned by the cell (for example read-only `explorer` audits and `isolation: "worktree"` parallel writers).
- **Workflow helpers**: `pipeline`, `scheduleDAG`, `parallel`, `checkpoint`, `store`/`load`, `phase`, `lines`, `grepLines`, `chunks`, and `workspace.budget()`.

## Reading Code Mode in the transcript

In the browser, each `run_code` call shows as a code cell: **JavaScript source**, the tool calls, sub-model queries and subagents it made, timings and output. On iPhone it appears like other tool results.

The bundled skills `using-code-mode` and `writing-code-workflows` load when they become relevant, such as after a failed cell; see [skills](skills.md#bundled-skills). To publish [HTML previews](html-previews.md), the agent can build files in `run_code` and call `display_html` directly.

## Security and isolation

The JavaScript runs in a separate worker process with its own OS sandbox with no filesystem or network access (`bwrap` on Linux, `sandbox-exec` on macOS). **If no sandbox backend is available, the worker runs without it**, with only a scrubbed environment. Every `tools.*` and `fs` call goes back to the session and follows its [sandbox policy](sandboxing.md), workspace boundaries and hooks (`PostToolBatch` reports them as `nested_calls`).
