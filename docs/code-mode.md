# Code Mode

Code Mode lets the agent write JavaScript that calls its tools, so it can search many files or digest huge logs and bring back only the result. Use it for large audits, noisy output or many parallel [delegates](concepts.md#delegates-jobs-and-watches). For a small edit, leave it off.

## Turn it on

Pass `--code-mode` to `evener` or `evener serve`:

```sh
evener --code-mode --model provider/model 'Audit every Go package for unchecked Close errors and summarize by package.'
```

**New session** in the browser has no Code Mode setting.

| Flag | Meaning |
| --- | --- |
| `--code-mode` | Adds a `run_code` tool next to the usual ones |
| `--tool-mode code_mode_only` | Turns Code Mode on and routes file, shell and search work through `run_code`. The default is `hybrid`; `direct` leaves `run_code` out |
| `--code-llm-model` | Model for the extra calls the code makes |

The code can call a model and start delegates itself, and those calls cost money too.

`llm.map` sends each prompt itself: return a prompt string or an options object with `prompt`. Calling `llm.query` directly in a builder throws before dispatch. After an `await` that guard does not apply, so calling `llm.query` there can still double the work.

## What you'll see

In the browser, each `run_code` call shows as a code cell with the JavaScript source, the tools, model calls and delegates it ran, timings and output. On iPhone it looks like other tool results.

## What the code can touch

The JavaScript runs in a separate process whose own sandbox has no filesystem or network access. **If your machine has no sandbox backend (`bwrap` on Linux, `sandbox-exec` on macOS), that process runs without one**, with only a scrubbed environment.

Every file or tool call the code makes goes back to the session and follows its [sandbox setting](sandboxing.md), workspace boundaries and hooks. With the sandbox off, it can do whatever the agent's other tools can.

The bundled [`using-code-mode` skill](skills.md#bundled-skills) teaches the agent the rest.
