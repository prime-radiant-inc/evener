# About pane: show every tool a session can call

Date: 2026-12-14
Status: approved

## Intent

A person looking at an agent or subagent wants to know what that session can
actually do. The About pane already lists the plugins a session loaded. It should
also list every tool available to that session, including tools contributed by
MCP servers. This answers "what can this session call?" for a root session and
for a subagent whose tool policy may be narrower than its parent's.

## Goals

- The About pane shows a session's full tool inventory, including MCP server
  tools, presented like the existing Plugins row.
- The list is the session's own inventory, so a subagent shows its own tools,
  not its parent's.
- A session whose daemon does not report tools shows no Tools row, exactly as an
  unreported plugin inventory shows no Plugins row.

## Non-goals

- No tool execution, enable/disable, or filtering from the About pane.
- No per-tool descriptions, schemas, or source grouping in the UI. The row is a
  name list, like Plugins.
- No new AppWire protocol fields. `EvenerDiagnostics.tools` already exists
  (`appwire/types_thread.go`); this change makes existing read paths populate
  it. The subagent's session-start event gains an internal field for the same
  purpose, because descendant thread projections are event-shaped.
- No MCP server status UI. The `mcp` diagnostics array stays out of the About
  pane; MCP tools are already present in the tool inventory under their
  namespaced names (`server__tool`).
- No change to the native phone client. This is the web About pane.

## Behavior

- In About, the Launch settings disclosure gains a **Tools** row beside
  **Plugins**. It lists the sorted names of every tool the session can call,
  including MCP tools, comma-separated, using the same value recipe as Plugins.
- `diagnostics.tools` is the source of truth: it lists every callable tool.
  Directly advertised tools (including deferred tools offered through
  `tool_search`) are included, plus, when `run_code` is advertised, every
  registered tool its nested bridge can invoke (including MCP tools). Provider-
  native web search is included once when the same profile, protocol, tool-mode,
  and network checks that govern model requests admit it. Tools neither route
  admits (for example `update_goal` with no configured goal) are omitted. Each
  entry carries `core`, `mcp:<server>`, `provider`, or `custom` source.
- Unknown inventory (`diagnostics` or `diagnostics.tools` absent) renders no row,
  matching the Plugins distinction between unknown and empty.
- Launch settings remains omitted when a session reports none of access,
  plugins, or tools.

## Data flow

### Root sessions

1. `agent/status.go` exposes the callable-tool inventory as a helper shared by
   `DetailedStatus` and the session-start path, using the session's advertised
   tool definitions, `run_code`'s nested admission rules, and the provider-native
   web search admission rule.
2. The daemon's outline `thread/read` projection copies tools; the full
   projection already does. Outline is the normal web read path
   (`HistoryOutlineV1`), so this is required for the row to appear.
3. The hub's `slimOutlineDiagnostics` preserves tools when it slims a live
   source's outline response.
4. `appwire-client/typescript/model.ts` `ThreadDiagnostics` gains
   `tools?: Array<{ name: string; source: string }>`.
5. `transcriptItems.ts` `threadFields` copies `tools` into the model, cloning
   entries like the other diagnostics catalogs.
6. `transcriptValidators.ts` `validDiagnostics` accepts and shape-checks
   `tools` so cached transcripts round-trip.
7. `sessionFacts.ts` gains `sessionToolNames(session)`, mirroring
   `loadedPluginNames`: sorted names, `null` for unknown, `[]` for an explicit
   empty inventory. Exported from the package root and documented in the
   package README.
8. `DetailsPanel.tsx` renders the row inside Launch settings.

### Subagent sessions

1. A descendant thread read returns its event-shaped projection and deliberately
   does not sample the child session (`server/appwire_read_handlers.go`). To
   give the child its own inventory without changing that read-cut contract:
   - `agent/events.SessionStartData` gains `Tools []appwire.EvenerToolInfo`.
   - `emitSessionStartEnvelope` fills it for subagent sessions from the shared
     callable-tool helper. Root sessions do not need it because their reads use
     the envelope.
   - `internal/appprojector` maps `SessionStartData.Tools` into the
     `ThreadStarted` projection's `Evener.Diagnostics.tools`, so
     `server.RecordDescendantAppEvent` stores it on the child thread and
     `appThreadForIDWithDiagnostics` returns it on the child's read.
2. The same client hydration, validator, helper, and UI steps as root sessions
   render the child's own inventory.

## Approaches considered

1. **Populate the existing `tools` field on the paths the web already reads
   (chosen).** Outline projection for roots, session-start event projection for
   subagents, then one shared client/UI path. Matches "like we show plugins"
   and keeps read-cut behavior unchanged.
2. **A separate Tools group with per-source subsections (Core / MCP / Custom).**
   More scannable for large inventories, but a new layout the request did not
   ask for and more code.
3. **Issue an on-demand full-diagnostics read when About opens.** Avoids
   changing outline payloads, but adds a round trip, loading state, and a second
   diagnostics source to reconcile with the thread model. The plugin row does
   not need it.
4. **Sample the child session's status during a subagent read.** Rejected: the
   single-thread read path is contractually cheap and cannot block on another
   session's locks; the list path's sampled-watches seam is deliberately not
   used by reads.

## Whole-journey test plan

- `agent` tests: a subagent's `SessionStartData` carries the callable tools
  with a source; `DetailedStatus` filters tools by direct and `run_code`
  admission (omitting `update_goal` without a goal, keeping tools reachable
  through `run_code`, including MCP tools) and includes provider-native
  `web_search` only when model-request admission allows it.
- `server/history_outline_test.go`: an outline `thread/read` retains tools
  (updated from the old assertion that it strips them).
- `server` descendant tests: a child `thread/read` returns the tools carried by
  its `SessionStartData`; a child started without an inventory still returns no
  diagnostics block; `statusOnly` `thread/list` child rows carry no tools.
- `cmd/evener-hub/history_outline_rpc_test.go`: the hub's slimmed outline keeps
  tools while continuing to drop MCP status, jobs, watches, hooks, agents, and
  skill diagnostics; saved skills and delegate diagnostics merge into a live
  descendant's partial diagnostics block while preserving its tools.
- `sessionFacts.test.ts`: `sessionToolNames` sorts names, keeps MCP-sourced
  tools, distinguishes unknown (`null`) from explicit empty (`[]`).
- `transcriptHistory.test.ts`: `threadFields`/`hydrateThread` retains and copies
  `tools`; a cached current-transcript round-trip preserves `tools` (validator
  accepts the new key and rejects malformed entries).
- `DetailsPanel.test.tsx`: a session reporting core and MCP tools shows both in
  the Tools row inside Launch settings; a session reporting no tools shows no
  Tools row.
- store tests: an accepted goal presence change or model switch refreshes the
  tracked and watched thread reads so the returned tool inventory updates.
- Targeted runs: the Go tests above, then the three Vitest files, then
  `npm run typecheck` and Biome on touched files. Full `make test-web` and the
  affected Go packages in CI.

## Acceptance criteria

- Given a root session whose `diagnostics.tools` contains a core tool and an MCP
  server tool, the About pane's Tools row shows both names on the normal
  outline read path.
- Given a subagent whose `SessionStartData` carried its own tools, that
  subagent's About pane shows its own inventory, not its parent's.
- Given a `code_mode_only` session with no goal, the Tools row omits
  `update_goal`; once a goal is configured it includes `update_goal`, and MCP
  tools reachable through `run_code` remain listed. Provider-native `web_search`
  appears only when the provider, protocol, tool-mode, and network checks admit
  it; a live goal or model change refreshes the row.
- Given a session whose diagnostics omit tools, no Tools row renders and the
  existing Launch settings omission behavior is unchanged.
- Product docs (`docs/product/session-activity.md`) mention the tool inventory
  in About's launch settings.