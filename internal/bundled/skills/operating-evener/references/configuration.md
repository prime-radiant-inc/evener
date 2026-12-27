# Configuration reference

Where Evener's settings live and how they merge. [Configuration](https://evener.org/docs/configuration.html) is the guide for people.

Sandbox mode, network access, repository trust and credentials are the user's decisions. Change them only when the user asks, and keep every setting they didn't ask to change.

## Which store holds what

| Setting | Store | Takes effect |
| --- | --- | --- |
| Model, reasoning, sandbox, limits, extension paths | `launch.toml` layers, or Settings and New session | next launch |
| Provider endpoint, protocol, model facts | `providers.toml` or the provider editor | hub reloads valid edits; new processes load their own copy |
| API key or OAuth sign-in | Connect provider / provider settings | named instance on that host |
| Hub listener, discovery paths, indexing | `hub.toml` and hub flags | hub restart |
| Shell environment | the shell or service manager that starts Evener | new process |
| Installed plugins | Extensions → Plugins | new sessions. Resume reloads the saved directories |
| MCP servers and MCP sign-in | Settings → Extensions → MCP servers, or `mcp.json` | server config: new sessions; sign-in changes: next retry or call |
| External harnesses | `acp-harnesses.toml` | next session on that harness |

Launch layers belong to hub launches. A direct `evener` command takes CLI flags and does not read `launch.toml`.

## Files

`<config-root>` is `${XDG_CONFIG_HOME:-$HOME/.config}/evener`. `<state-root>` is `${XDG_STATE_HOME:-$HOME/.local/state}/evener`. XDG variables are read from the host process's environment.

| File | Purpose |
| --- | --- |
| `<config-root>/hub.toml` | hub process configuration |
| `<config-root>/launch.toml` | user-wide launch defaults |
| `<cwd>/.evener/launch.toml` | shared repository settings, ignored until trusted |
| `<cwd>/.evener/launch.local.toml` | private project overrides, ignored until trusted; keep out of Git |
| `<config-root>/providers.toml` | provider instances and model overrides |
| `<config-root>/credentials.toml` | literal credentials by instance |
| `<state-root>/auth/<instance>.json` | OpenAI Codex sign-in |
| `<state-root>/auth/github-copilot/<instance>.json` | GitHub Copilot sign-in |
| `<state-root>/mcp-oauth/` | MCP OAuth credentials and client registrations |
| `<state-root>/acp-harnesses.toml`, `acp-harnesses-managed.toml` | external harness registry and hub-managed metadata |
| `<config-root>/mcp.json`, `<git-root>/.evener/mcp.json` | MCP servers, separate from launch merging; the project file is ignored until trusted |

- `EVENER_LAUNCH_CONFIG_ROOT` moves the user launch configuration: unset uses the config root, empty disables the user layer, an absolute path replaces the root, relative paths are refused.
- `EVENER_STATE_DIR` selects one invocation's project and session state directory. It does not move the state root or sign-in store.
- Launch files are read from the selected working directory, with no upward search. MCP project config is at the Git root.
- The old `<config-root>/projects/<id>/launch.toml` applies only while there is no trusted `launch.local.toml`. If it can't be read or parsed, new sessions in that project don't start; `evener mcp status` and the MCP servers list in Settings skip it with a diagnostic.

## Merge rules

Order, later wins: user `launch.toml`, trusted repository `launch.toml`, trusted `launch.local.toml`, this launch's overrides. An untrusted file contributes nothing, not even a stricter sandbox.

The user approves each project file in **Project settings** with **Trust this file**. Approval covers the file's settings, so changing one outside Settings needs a new approval; changing only comments or formatting does not. Plugin directories and prompt files a settings file points to are not covered. Every `mcp_configs` file named by a project launch file needs its own approval, covering its exact content, in the same place as `mcp.json`, unless the user's own settings or launch overrides also name it. Saving project overrides in Settings approves the saved file, and refuses to overwrite an unapproved `launch.local.toml` on disk until the user approves or deletes it. After you edit one of these files, tell the user it is waiting for their review; approving it is their decision.

| Value | Rule |
| --- | --- |
| String | last non-empty value wins; empty inherits |
| Boolean or integer | last explicit value wins, including `false` and `0` |
| `skills_dirs`, `plugin_dirs`, `mcp_configs`, `mcps` | appended in layer order, not deduplicated |
| `model_fallbacks` | whole list replaced; `[]` clears |
| `enabled_plugins` | Launch only. Use `launchOverrides.enabledPlugins` in AppWire. Omission uses defaults, `[]` selects none. Keep it out of TOML |
| `non_interactive` | per launch or TOML; not in Settings |
| `commit_provenance` (`coauthor` default, `off`) | user and per-launch only |
| `app_replay_size` | user layer only |
| `[env]` | merged by key |
| System prompt mode | a new mode replaces the file or text |
| `system_prompt_append` (legacy) | first file only |

A user-layer `sandbox` other than off is a floor: a per-launch override may be equal or tighter, not weaker.

Duplicate inline MCP names produce a diagnostic, and the later definition wins.

### Common fields

| Field | Default |
| --- | --- |
| `model` | none (`EVENER_MODEL` if unset) |
| `reasoning_effort` (`minimal`, `low`, `medium`, `high`, `xhigh`, `max`, `none`) | none (`EVENER_REASONING_EFFORT`) |
| `fast_cheap_model` | primary model |
| `sandbox` (`off`, `read-only`, `workspace-write`, `restricted`) | `off` |
| `sandbox_net` | `true` |
| `worktree_dir` (where new managed worktrees go: an absolute path, used as `<dir>/<project id>`, or a directory inside the main checkout) | `<state root>/worktrees` |
| `context_strategy` (`compact`, `session-log`, `ooda`) | `compact` |
| `compact_at_percent` | `90` |
| `provider_idle_timeout` | `10m` |
| `openai_responses_continuation` (`off`, `auto`) | `off` (`EVENER_OPENAI_RESPONSES_CONTINUATION`) |
| `max_rounds` (tool-call rounds per input) | unlimited |
| `max_subagent_depth` | `2` |
| `max_concurrent_delegate_turns` | `50` |
| `memory_enabled` | `true` |
| `api_log` | `false` (`hub.toml`'s `api_log` sets the hub default) |

Configured values beat the environment fallbacks. `max_rounds` does not limit file access: one round can make several tool calls.

### Example

User `launch.toml`:

```toml
reasoning_effort = "medium"
sandbox = "workspace-write"
sandbox_net = false

[env]
LANG = "en_US.UTF-8"
```

A project `launch.local.toml` with `reasoning_effort = "high"` changes only the effort.

## Refused environment variables

- Names containing `API_KEY`, `_KEY`, `TOKEN`, `SECRET`, `PASSWORD` or `CREDENTIAL` (any case), in every layer. Put credentials in the credential store; do not rename a key to get past this.
- `EVENER_MCP_OAUTH_STORE_ROOT`, in every layer.
- The hub sets `EVENER_HUB_STATE_ROOT` and `EVENER_MCP_OAUTH_STORE_ROOT` itself.

## Paths in launch files

Paths in a project's `launch.toml` must be relative to the working directory without leading out of it or escaping through a symlink. Paths in `launch.local.toml` can be absolute, or relative under the same containment rule. `~/` is refused in both. Paths in the user layer must be absolute. Invalid entries are dropped with a diagnostic.

## Commit provenance

`coauthor` asks the model to end commit messages with an Evener `Co-authored-by` trailer naming the version, model, host and session ID. It covers only messages the model writes, so scripted commits, `git merge --no-edit`, rebases and GitHub-created commits have none. On a direct run use `--commit-provenance=off`.

## Reload rules

- Provider file edits in the hub are noticed about every five seconds. An invalid edit keeps the last good configuration and blocks writes. A file invalid at hub startup leaves only implicit instances until repaired.
- Credential command expressions are cached, not rerun for each token.
- Changing plugin defaults leaves running sessions alone. `--resume-with` starts a new session that can choose again. Ordinary resume reads the saved directories and can skip a plugin that no longer loads.
- Project and plugin MCP configs refuse command expressions, including files that only a project's launch files name; user and explicit MCP files allow them.

Provider merge rules and credential resolution order are in `use_skill(skill_name="operating-evener", doc="references/provider-config.md")`. API clients can use `evener/launch/schema` and `evener/launch/resolve`.
