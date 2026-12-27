# Run an ACP harness on a workspace host

Choose the **host** that owns the workspace, then choose an installed **harness** on that host. The vendor's program runs the conversation. By default it uses its own tools. In Full mode it uses Evener's tools. Evener carries your text, displays the activity it observes, and routes Stop and permission answers to the running session.

```mermaid
flowchart LR
  Client[Web or phone] -->|AppWire| Hub[Workspace host's hub]
  Client -->|AppWire| Controller[Connected hub]
  Controller -->|AppWire| Hub
  Hub -->|AppWire| Owner[Detached Evener session owner]
  Owner <-->|ACP v1 over stdio| Agent[Installed harness]
```

## Who owns a turn

The hub routes AppWire requests. A detached worker on the workspace
host owns the thread, so restarting the hub need not interrupt a
prompt. [Serve](../../cmd/evener/serve.go) selects the ACP path
before native model execution. Even when Evener hosts tools, the
harness runs the model loop. A resume keeps the saved harness and
working directory.

The [ACP client](../../internal/acpclient/session.go) checks the
protocol version and opens a vendor session over stdio. To rejoin
one after the process exits, the new process must advertise resume
support and accept `session/resume` with the saved vendor ID. The
transcript records what the worker observed. It cannot restore
vendor state. A failed restore leaves history available.

### Separate admission from delivery

[The input worker](../../cmd/evener/serve_acp_input.go) records the
claimed input in the transcript and incorporates the claim before
`StartPrompt`. A receipt can exist before delivery. A recorded prompt
can still fail before dispatch. After a crash, `recoverInputs` compares
the journal with the transcript. It can recover unsent work and mark
an interrupted or uncertain turn. Keep the same client mutation ID on
redelivery. Never send a fresh prompt to test whether an uncertain
turn ran. See [recovery](#route-and-recover-a-thread).

### Answer a permission request once

[The root worker](../../cmd/evener/serve_acp_permissions.go) accepts
requests during a live turn outside internal compaction. It allows
up to 32 pending requests and 1 to 32 options per request. Each
option needs a name and a distinct nonempty ID. Show the scope the
harness offers. An always-allow choice can affect later calls.

The request ID includes the thread, worker boot generation, and a
counter. For a human decision, send the thread's `ref`, the card's
`requestId`, and the chosen `optionId` through
[`evener/acp/permission/resolve`](../../server/appwire_acp_permission.go).
A Manager cannot decide. Resolving removes the request under
lock, so a second answer conflicts. The ACP client checks the session
and active turn and accepts only an offered option. Cancellation or
an invalid answer cannot grant permission. Account for the
[Full Pi adapter](../../cmd/evener/serve_acp_full_pi.go), which can
approve Evener tool requests before a card appears. A
[delegated child](../../cmd/evener/serve_acp_delegates.go) cancels
requests outside its adapter's automatic approvals.

## Install from Settings

Open **Settings → Agent setup → External harnesses** and pick the host that owns the workspace. Each built-in harness has two layers:

- **The agent is yours.** Install `claude`, `codex`, `pi`, `opencode`, or `agy` with the vendor’s own tools, plus [Node](https://nodejs.org/en/download) for the connectors that run on it. The agent upgrades with your tooling, and the next session uses the new version.
- **The connector is Evener’s.** Settings installs and manages the pinned, hash-verified ACP adapter under the host account. OpenCode and Antigravity speak ACP natively, so they have no connector.

| ID | Agent and vendor install | Connector |
| --- | --- | --- |
| `claude` | `curl -fsSL https://claude.ai/install.sh \| bash`, or `npm install -g @anthropic-ai/claude-code@latest` ([Anthropic setup](https://docs.claude.com/en/docs/claude-code/setup)) | `claude-agent-acp` 0.113.0, a native binary |
| `codex` | `npm install -g @openai/codex` or `brew install --cask codex` ([Codex README](https://github.com/openai/codex)), plus Node | `codex-acp` 2.12.1 |
| `pi` | `curl -fsSL https://pi.dev/install.sh \| sh` ([Pi README](https://github.com/earendil-works/pi)); the vendor requires Node 22.19 or newer | [Atrium `pi-acp` 0.1.23](https://github.com/atrium-cloud/pi-acp/releases/tag/v0.1.23), a single executable from the release ZIP |
| `opencode` | `curl -fsSL https://opencode.ai/v2/install \| bash` or `npm i -g @opencode/cli@latest` ([OpenCode README](https://github.com/anomalyco/opencode)) | none; native ACP |
| `antigravity` | `curl -fsSL https://antigravity.google/cli/install.sh \| bash` ([Antigravity CLI setup](https://antigravity.google/docs/getting-started?tab=cli)) | none; native ACP |

**Install connector** publishes only Evener’s connector for the harness; it does not enable the harness. **Enable** is a separate step: it requires the connector, the agent, and Node where the connector needs it, and offers the harness in New Session once all of them resolve. Each row in the External harnesses list summarizes the harness’s availability, active operation or attention state, tool mode, and resolved agent/connector versions, and opens a detail sheet holding the full facts and controls: the resolved connector with its name and pinned version, the resolved agent with its name and path, the agent version once **Check** has probed it, a missing fact naming an absent operator program with the vendor source that installs it, shadowed copies of the agent or Node later on `PATH`, the profile's latest failure with its class and next step, and a leftover note for files a pre-upgrade Evener release installed. Harnesses that support full-tools mode (`antigravity`, `claude`, `pi`) also offer a **Tool mode** switch (**Traditional** vs **Full (Evener tools)**) in the detail sheet, backed by `evener/harness/setMode`, which atomically edits `[mcp.<id>] mode` in `acp-harnesses.toml` in place while preserving comments, formatting, symlink targets, `[[harness]]` entries, sibling `[mcp.*]` tables, and existing `tools`/`children` keys; when `pi` is set to `full` on a host with `pi < 1.10.0`, the Pi row flags the upgrade requirement and its detail sheet shows the version-floor warning inline. A manual harness reports its configured command as the manual command; it reports an agent path and version only when the entry identifies the underlying agent. Settings keeps its enabled selections separate in `acp-harnesses-managed.toml` (only the **Tool mode** switch writes to `acp-harnesses.toml`), and a manual entry takes precedence even if its executable is missing.

**Check connection** opens a disposable ACP session without sending a model prompt and probes the agent’s version. A successful check proves the connector can open a session; it does not prove the account can run a model.

**Remove** appears when the host holds managed files for the row, including a damaged connector publication and pre-upgrade leftovers, and deletes that managed directory. It keeps the enabled selection, saved threads, and your own installations; it asks for confirmation and is refused while a live session runs the harness. A leftover note carries the same action, and Settings never removes leftover files automatically.

On Linux, only the native `claude-agent-acp` connector carries Evener’s glibc floor of 2.26. The node-based connectors run on your Node, so your agents and Node run with your installation’s own compatibility. Settings checks the loader before offering or downloading a connector that needs it, re-probes the loader within a minute of polling, and checks again before downloading.

If the vendor requires sign-in, follow its instructions on the selected host under the account that runs the harness. Settings resolves the agent and its companions on the host service’s `PATH`. If the login tool is missing or you configured a manual override, Settings leaves the command to you. Evener does not collect the vendor’s credentials.

For managed Pi, open **Sign-in instructions** in web Settings even if **Check connection** succeeds. Run the displayed `pi` command on the host, choose a provider in Pi, then try a prompt. Pi can open an ACP session without a provider and fail on the first prompt without requesting sign-in.

If a connector installation fails, Settings distinguishes a full disk or quota, a download failure, and a verification failure. It shows a general failure for other causes. Raw installer errors stay out of the response.

While Settings is open, the host checks the files recorded for an Evener-managed connector. If a required file is missing, or inspection finds damage, the host keeps the registration but stops offering that harness in New Session. Settings identifies the component when possible and clears the previous connection check. Reinstall the connector on that host. Once it passes its checks, the harness is available again without re-enabling it. When repair cannot succeed, **Remove** deletes the damaged managed publication, and a fresh **Install connector** publishes it again. Saved threads remain readable throughout.

**Stop offering** removes a Settings-managed selection from New Session. It leaves installed files, running sessions and saved history alone. A stopped session may need the selection enabled again before it can resume.

### Migrating from bundled installations

Earlier Evener releases installed the agent and a private Node beside the connector. Those managed directories no longer supply an agent or Node: agents come from your `PATH`, and only the connector’s recorded files matter. Files beyond the current connector receipt show as leftover; they are inert and never damage a thread. **Remove** clears them and reclaims roughly 1 GB on hosts that had the full bundles. A host without Node loses the Pi and Codex connectors until you install Node.

**Upgrading Pi from `pi-acp` 0.0.35 or a private-Node bundle:** Stop the host’s running Pi sessions, open the Pi detail sheet in Settings, choose **Remove**, then **Install connector**. Evener blocks new launches and resumes with the old launcher until you replace it. Settings shows the replacement version in the install prompt and leaves the version blank beside the blocked connector. Both steps keep the enabled selection, saved threads and your Pi installation. Resume an existing thread to continue its Pi session.

## Register a harness manually

For a custom harness or an installation you manage yourself, configure the program **on the chosen host**, under the account that runs it. Add a table for each harness you want to offer in `acp-harnesses.toml` under the host's [default state root](../../envvars/userdirs/userdirs.go). This is `$XDG_STATE_HOME/evener` when `XDG_STATE_HOME` is absolute and `~/.local/state/evener` otherwise. The project and `EVENER_STATE_DIR` do not move it.

```toml
[[harness]]
id = "opencode"

[[harness]]
id = "pi"
env = ["PI_ACP_PI_BIN", "PI_ACP_SUBAGENTS"]
```

For a **manual** Atrium connector, set `PI_ACP_PI_BIN` to the absolute path of `pi` and `PI_ACP_SUBAGENTS=0` in the host service’s environment. The `env` list above passes those values through. Managed Pi sets both automatically and needs no `[[harness]]` entry. Similarly, for a **manual** standalone `claude-agent-acp` without a bundled sibling `claude` binary, allowlist `CLAUDE_CODE_EXECUTABLE` in `env`; managed Claude sets `CLAUDE_CODE_EXECUTABLE` automatically to the operator’s resolved `claude`.

A built-in recipe resolves its connector from Evener's managed directory and its agent on the host process's absolute `PATH` entries. Settings-managed built-ins run Evener's managed connector. A manual entry resolves its command on the host `PATH` only: that holds for a manual override of a built-in id too, because the override replaces the built-in resolution entirely and Evener's managed connector is not used for that row. A manual entry wins even when its executable is missing. The hub inherits the `PATH` of the service that starts it, so an agent installed for an interactive shell only is invisible to a hub started by launchd or systemd; install the agent where that service's `PATH` reaches. A missing agent omits that profile from discovery; listing profiles starts no harness and proves neither login nor model access. For an installation outside that path, specify the absolute executable and its **complete** argument list. `env` names host environment variables to pass, not values to store in the file:

```toml
[[harness]]
id = "office-claude"
label = "Office Claude"
command = "/opt/agents/bin/claude-agent-acp"
args = []
env = ["ANTHROPIC_API_KEY"]
```

A custom ID needs an explicit command. The same override works for a built-in ID (for OpenCode, include `args = ["acp"]`). The profile passes eligible path, home, user (`USER`, `LOGNAME`), XDG, temp, and locale settings; extra variables need an explicit name. `EVENER_*` variables stay out of the child environment. Protect the registry as executable configuration. Set up a dedicated OS account or isolation outside Evener if the harness should not see your normal workspace, home, network, or credentials. The bridge provides no default sandbox for the vendor process tree.

When the host or project requires Evener’s sandbox, the hub will neither start a new harness nor restart a stopped one. You can still read saved history and reattach to a running owner. A project file cannot waive the host’s isolation setting. A saved network preference has no effect when the sandbox is off.

To start a conversation from the web or phone, open a new session, select the workspace host and its registered harness, then choose the working directory. The hub starts the worker. To run the same worker directly from a terminal on that host, use the workspace as your current directory:

```sh
evener serve --acp-harness opencode --dir "$PWD" --addr 127.0.0.1:0
```

When the selected harness advertises select-type config options, the web's New Session offers the option in the `model` category through the same model picker Evener sessions use, in the same slot at the end of the composer's control row, with the option in the `thought_level` category beside it in the same quiet effort control. The chosen values ride the launch as the session's initial config options; the harness ignores any it does not know, and a harness without advertised options shows no controls. To pass the same values from a terminal, repeat `--acp-config-option <option id>=<value>`.

### Launch recipes and observed results

Each ID below works with a single `[[harness]]` table and no `command` override. Run the setup commands yourself, in a terminal on the host. They do **not** belong in `args`.

| ID | Program and fixed arguments | Setup for model work | Empty-home Evener `session/new` |
| --- | --- | --- | --- |
| `opencode` | `opencode acp` (native; the agent is your installation) | Use `opencode auth login` to configure a provider that needs a login. | Created a session. |
| `pi` | `pi-acp` (Atrium 0.1.23), with `PI_ACP_PI_BIN` pointing to your `pi` | Run `pi` to configure a provider. | Created a session. The first prompt needs a configured provider. |
| `antigravity` | `agy acp` ([native Google Antigravity CLI](https://antigravity.google/docs/cli/acp); the agent is your installation) | Run `agy acp --login` separately for interactive authentication. | Failed at new; Antigravity requested authentication. |
| `claude` | `claude-agent-acp` (Evener's pinned [`@agentclientprotocol/claude-agent-acp`](https://github.com/agentclientprotocol/claude-agent-acp/tree/764fb84f9f668dc1b490aa726ee982c1e53ccd7e) connector, 0.113.0), with your `claude` on `PATH` | Use `claude auth login` or allowlist `ANTHROPIC_API_KEY` for a configured account. | Created a session. A session ID does not prove an authenticated turn. |
| `codex` | `codex-acp` (Evener's pinned [`@agentclientprotocol/codex-acp`](https://github.com/agentclientprotocol/codex-acp/tree/5fa267a01c4a6eae1b26d3852ee2bab84bd37354) connector, 2.12.1), with your `codex` on the child's `PATH` | Set up the host account with `codex login`. The adapter also supports a preconfigured gateway; see the loopback check below. | Failed at new; Codex requested authentication. |

All five profiles negotiated ACP v1. The Evener transport distinguishes a vendor's authentication requirement from other startup failures, and a failed launch leaves a [structured diagnostic](#diagnose-a-harness-that-will-not-start) instead of vendor output in error strings. OpenCode, Claude, and Codex returned assistant text and `end_turn` through Evener against scripted loopback **providers**. Managed Pi with Lunaroute continued an existing Pi session after a restart, called Evener tools and ran a delegated child.

At the tested versions, Claude and Codex advertise config options a session can start with (a model selector and a reasoning-effort selector among them); OpenCode and Antigravity advertise none.

With `evener serve --acp-harness codex` and the adapter's `INITIAL_AGENT_MODE=read-only`, the loopback provider requested `touch ./marker.txt` in an empty workspace. `thread/read` exposed the vendor's permission options before the marker existed. The rejection had `optionId: "cancel"` and `kind: "reject_once"`. Passing that offer's ID to `evener/acp/permission/resolve` cleared the request; AppWire reported a failed command and an interrupted turn, and the marker remained absent. The [upstream shell-approval tests](https://github.com/agentclientprotocol/codex-acp/blob/5fa267a01c4a6eae1b26d3852ee2bab84bd37354/src/__tests__/integration/shell-approval.test.ts) also exercised **allow** using the upstream client; the Evener check exercised rejection only.

## Diagnose a harness that will not start

Run these on the host that runs the harness, under the account that runs the hub.

`evener doctor harnesses [--harness <id>] [--json]` is read-only. It prints the records root and, for each registered profile, the connector, the agent path, a missing program with its install pointer, shadowed copies of the same program later on `PATH`, Node, the MCP mode when set to `full`, any full-mode version-floor error (such as `pi < 1.10.0` with `[mcp.pi] mode = "full"`), and the profile's latest failure. It says when your shell resolves a different connector, command, agent or `PATH` than the one recorded with the failure, which is the usual reason a harness works in a terminal and fails under the hub. See [Register a harness manually](#register-a-harness-manually) for why a hub started by a service sees a different `PATH`. The command exits 1 when a registered profile is not launchable (including a Pi binary below `1.10.0` configured for `mode = "full"`) or the registry cannot be read (a parse or validation error, reported with that file's path and the reason). The `doctor_evener` agent tool exposes it as command `harnesses` without the Detail tier below.

`evener harness check <id> [--json]` opens and closes one ACP session in a temporary directory, using this shell's environment and without the hub's sandbox admission. It exits 0 when a session opened, 1 when it did not, and 2 for a usage error, and it writes no record. A pass proves neither login nor model access.

Each profile keeps at most one latest-failure record, `harness-diagnostics/<id>.json` under the host [state root](../../envvars/userdirs/userdirs.go). The hub writes it for Settings checks and for fresh starts it spawned; the worker writes it for resume failures, delegated children, and a harness that exits on its own mid-session. A later successful launch, a successful Settings check, **Disable** or **Remove** deletes it; `evener harness check` never does. The record only informs: it never blocks a launch. The hub's own resolution and sandbox admission refusals write none. A launch config the hub cannot read fails with its own error and carries no diagnostic, because it is not a harness failure.

Settings shows the same facts inside each harness’s detail sheet (while the list row flags active failure state): shadowed copies, the latest failure's class and next step, and the `evener doctor harnesses --harness <id>` command to run on that host. The inventory poll carries only the Summary tier. Expanding the detail sheet's harness output reads the Detail tier from the selected host's own record, so a remote host answers from its own file, and the **Copy diagnostics** control in that output copies the failure report: the latest-failure block `evener doctor harnesses` prints, and exactly what `evener harness check` prints. `Connection` still reports the last **Check** result, not the latest failure. Settings shows no failure for a record it cannot read, and `evener doctor harnesses` on that host reports the unreadable record.

A diagnostic holds the failure class and next step, the launch step, elapsed time, exit code or signal and whether Evener stopped the process, the resolution facts with shadowed copies (for a manual entry, the configured command path; one whose command does not resolve is classed `spawn_failed`), the connector name and version from `initialize`, the agent version, the launcher, the working directory and the time. The Detail tier, shown by the host's `evener doctor harnesses`, by the Settings expand, on New Session and Resume failures, and in the conversation of a thread whose harness died or could not resume, adds the `PATH` the harness received, the host account, each declared env name marked set or unset, the registry's read error, the peer's JSON-RPC error, the last 16 KiB of stderr, and Evener's own error text for the failure (`error`), which explains an `unknown` class such as an MCP setup failure. The record stores elapsed time as `elapsed_ms`, and the Summary tier keeps `next_step`. Env values are never shown. Output is stripped of escapes and control characters and forced to UTF-8, and any secret value Evener handed the harness (declared env values, the MCP grant, manual-entry arguments) of at least 8 bytes is replaced. Error strings, wire error messages, hub log lines and the settled run of a failed delegated child never carry harness output. A delegated child that fails to start settles its run with the diagnostic class as the reason and the Summary tier as the summary. A fresh start the hub stops because it did not bind in time is recorded as `timed_out` with what the worker saw; a start you cancel records nothing.

A fresh start that provably created no session is refused: the worker exits 80 for an authentication requirement and 81 for any other cause, and the draft stays retryable after you repair the harness. A `session/new` write that failed before the whole request reached the harness counts as never sent. A start where `session/new` was sent and never answered, whose answer Evener cannot read (stdout output that is not JSON, a line longer than Evener reads, or a reply carrying a session id that Evener's ACP library would drop), or whose exit could not be confirmed, is uncertain, because a session may exist.

A failed New Session or Resume returns the diagnostic at the Detail tier in the error's data, with the headline, the next step and the rendered Detail text that Settings shows. New Session and Resume harness show the failure's headline and next step, with the full report behind a disclosure. On the web that disclosure has a copy control. The iPhone app shows the same. New Session shows a start's diagnostic only while the form keeps the host and harness that failed. On the web the diagnostic belongs to the draft and to that host and harness, and returns when both match again. On iPhone, changing the host or harness clears it, changing back does not restore it, and a later failed Start shows its own. The hub's error message keeps its own lifetime. When the host list refreshes, a blocked start (the hub reported retry as blocked) keeps its message and diagnostic untouched on iPhone. A failed start that can still be retried safely keeps its hub message on iPhone. The hub's own refusals carry one too: `sandbox_refused` when sandbox admission refuses the launch, and the resolution classes (`not_enabled`, `program_missing`, `connector_unavailable`, `spawn_failed`, `registry_unreadable`) when the harness no longer resolves. Those refusals run neither the agent nor its version probe and write no record. A Resume the hub refused leaves the thread resumable: it stays readable, and **Resume harness** works again once the cause is repaired. A worker that fails while restoring its session after it registered does not fail the Resume; it serves the saved history read-only.

A thread keeps the diagnostic of a harness that exited on its own or could not restore its session. The worker saves it in the thread's session directory, so it survives the owner's exit, and records the same failure in the profile history. `thread/read` carries it at the Detail tier, and the conversation shows it beside the failure, including after the owner exits and **Resume harness** is on offer. `thread/list` rows never carry it. A harness Evener stopped (shutdown, Stop, or a fault in the journal) leaves nothing. A successful Resume clears the diagnostic, and so does a failed Resume that builds none, so an earlier report never sits beside the new failure. Deleting the thread removes it. A saved diagnostic the hub cannot read is skipped; the thread still opens. A read whose metadata file cannot be read still shows the saved diagnostic. An open conversation re-reads when the owner publishes the failure or its diagnostic, so it shows both without reopening.

## Qualify one installation

From an Evener source checkout, run the [transport test](../../internal/acpclient/live_profile_test.go) with the selected host's registry and executable path:

```sh
EVENER_LIVE_TESTS=1 go test -p 2 -count=1 -v ./internal/acpclient \
  -run '^TestLiveProfile$' -args -acp-profile=opencode
```

This requests a new session in a temporary workspace with an empty home and no account variables. It sends no prompt. For managed Pi, use `-acp-profile=pi`. For Antigravity or Codex, use that profile ID and append `-acp-expect-auth` to test the expected sign-in requirement. This passes only on the typed ACP authentication error; it does **not** create a session. Any other startup failure remains an error.

**A model turn can spend credits.** Only add `-acp-prompt` when you want the test to use the profile's normal home and allowed environment, ask for a one-word answer, and check for assistant text and `end_turn`. The qualification observer cancels permission requests; a harness may still use its own tools under its own policies. Neither a credential nor `EVENER_LIVE_TESTS=1` alone launches a harness.

### Repeat the Codex text check without an account

Use the connector versions above, your installed `codex`, a Node that runs the connector, and the pinned upstream fixture. This substitutes only the provider's HTTP responses. In a terminal in the Evener checkout:

```sh
lab=$(mktemp -d)
go test -p 2 -c -o "$lab/qualification.test" ./internal/acpclient
mkdir -p "$lab/home" "$lab/state/evener"
printf '[[harness]]\nid="codex"\nenv=["DEFAULT_AUTH_REQUEST","NO_PROXY","HTTPS_PROXY","HTTP_PROXY"]\n' \
  > "$lab/state/evener/acp-harnesses.toml"
curl -fsSLo "$lab/provider.ts" https://raw.githubusercontent.com/agentclientprotocol/codex-acp/5fa267a01c4a6eae1b26d3852ee2bab84bd37354/src/__tests__/integration/mock-responses-server.ts
cd "$lab"
printf 'Lab directory: %s\n' "$lab"
node --input-type=module -e 'import {startMockResponsesServer,textResponse} from "./provider.ts"; const s=await startMockResponsesServer(); s.enqueue(textResponse("Qualification")); console.log(s.baseUrl)'
```

In a second terminal, set `lab` to the printed directory and `url` to the printed `http://127.0.0.1:<port>/v1`. Put the installed `codex-acp` and Node on `PATH`. Run once per fixture reply:

```sh
env -i PATH="$PATH" HOME="$lab/home" XDG_STATE_HOME="$lab/state" \
  NO_PROXY=127.0.0.1,localhost HTTPS_PROXY=http://127.0.0.1:1 HTTP_PROXY=http://127.0.0.1:1 \
  DEFAULT_AUTH_REQUEST="{\"methodId\":\"gateway\",\"_meta\":{\"gateway\":{\"baseUrl\":\"$url\",\"headers\":{}}}}" \
  EVENER_LIVE_TESTS=1 "$lab/qualification.test" -test.v -test.run '^TestLiveProfile$' \
  -acp-profile=codex -acp-prompt
```

Expect `received assistant text and end_turn`. Stop the fixture with Ctrl-C. The temporary directory contains the compiled test and disposable harness state.

### Pi and OpenCode with the same provider

To serve every Responses request, replace `s.enqueue(textResponse("Qualification"))` in the fixture command with `s.setResponseHandler(() => textResponse("Qualification"))`.

Use a new temporary `HOME` and registry for each check. Replace `LOOPBACK_URL` below with the fixture's printed `/v1` URL. `loopback-only` is a dummy string; the fixture ignores authentication.

- **Pi:** Put Atrium’s `pi-acp` on `PATH`. Pass `PI_ACP_PI_BIN="$(command -v pi)"` and `PI_ACP_SUBAGENTS=0` in the `env -i` command and allowlist both names in the manual registry. In `~/.pi/agent/models.json`, register the custom provider below. In `~/.pi/agent/settings.json`, set `{"defaultProvider":"fixture","defaultModel":"pi-fixture-01"}`.

  ```json
  {"providers":{"fixture":{"baseUrl":"LOOPBACK_URL","api":"openai-responses","apiKey":"loopback-only","models":[{"id":"pi-fixture-01"}]}}}
  ```

- **OpenCode:** In `~/.config/opencode/opencode.json`, point the built-in OpenAI provider at the fixture. The model ID selects its wire format; no OpenAI account or model is involved.

  ```json
  {"enabled_providers":["openai"],"model":"openai/gpt-5.2","small_model":"openai/gpt-5.2","provider":{"openai":{"options":{"baseURL":"LOOPBACK_URL","apiKey":"loopback-only"}}}}
  ```

Use the second-terminal command above with the matching registry ID and `-acp-profile=pi` or `-acp-profile=opencode`. Omit `DEFAULT_AUTH_REQUEST`. Keep the proxy settings and allowlist their names in `env`. For OpenCode, also set `OPENCODE_DISABLE_AUTOUPDATE=1`, `OPENCODE_DISABLE_DEFAULT_PLUGINS=1`, and `OPENCODE_DISABLE_MODELS_FETCH=1` and allowlist their names. This check needs only the installed programs and the loopback fixture.

### Claude with a local Messages endpoint

Claude uses a different wire format. The check served the repository's [Anthropic Messages SSE response](../../llm/provider_wire_testkit_test.go) at `POST /v1/messages`. In an empty home, the `claude` profile passed `ANTHROPIC_BASE_URL` pointing to that loopback server and `ANTHROPIC_API_KEY=loopback-only`, a placeholder the server ignored. `TestLiveProfile -acp-profile=claude -acp-prompt` reached the fixture twice. The adapter sent the fixture's exact `hello` as an ACP `agent_message_chunk` with text content, followed by `stopReason: end_turn`.

### Qualify `mode = "full"` end-to-end

To verify full tool replacement (`read_file`, `edit_file`, `shell`, `task_list`, and optionally `compact_context`) against an installed Antigravity, Claude Code, or Pi harness in a disposable workspace:

```sh
EVENER_LIVE_TESTS=1 go test -count=1 -v ./cmd/evener \
  -run '^TestLiveACPFullProfile$' -args -acp-full-profile=claude
```

Add `-acp-full-compact` for compaction-capable harnesses (`claude`, `pi`) to exercise `compact_context` over MCP. Like `TestLiveProfile`, this sends live prompts only when both `EVENER_LIVE_TESTS=1` and `-acp-full-profile` are set.

## Give the harness Evener’s MCP tools

An ACP session starts in `traditional` mode without Evener’s tools. Opt a
profile in with an overlay table in the same `acp-harnesses.toml`:

```toml
[mcp.pi]
tools = true
```

Use this table for Settings-managed harnesses too. It preserves
the connector check, command, and private bin directory. A second
`[[harness]]` definition can shadow the managed entry.

The registry must parse as TOML. Within a valid file, the
[profile loader](../../internal/acpprofile/profile.go) decodes each
MCP table separately. An unknown key invalidates that table. A bad
value for `tools`, `mode`, or `children` loses just that value.
The defaults are no tools, Traditional mode, and no children.
A valid Full mode still implies tools. An invalid mode leaves a valid
`tools = true` in effect. The Settings switch changes the mode and
preserves the other grants.

Start a new session for new grants. For the restore rules and
failure cases, see [ACP tool calls](../internals/acp-tools.md).

### Modes: `traditional` and `full`

Switch a supported harness (`antigravity`, `claude`, `pi`) between `traditional` and `full` either from **Settings → Agent setup → External harnesses** (via the **Tool mode** switch, backed by `evener/harness/setMode`) or by setting `mode` in `[mcp.<id>]` inside `acp-harnesses.toml`:

- `mode = "traditional"` (default): the vendor harness owns its own system
  prompt, built-in tools, and subagents; `tools = true` optionally adds
  Evener’s ten surface tools (`notes_*`, `urls_*`, `task_list`, `memory_*`),
  and `children = [...]` optionally adds ACP delegation tools.
- `mode = "full"`: Evener replaces the vendor harness’s built-in prompt, tools,
  and subagents with Evener’s native system prompt and full tool registry
  served over the private `evener` stdio MCP helper. `mode = "full"` implies
  MCP tools without needing `tools = true`.

```toml
[mcp.antigravity]
mode = "full"
children = ["antigravity"]
```

In `full` mode, the worker hosts a headless tools-only Evener session sharing Evener’s native tool surface: file, search, shell, background job, watch, web fetch, skill, note, URL, task, goal, transcript, memory, code-mode, and external MCP tools, plus interactive `ask_user` on interactive roots. It omits `communicate` because ACP owns assistant replies, omits `manage_worktree` because external vendor processes keep a fixed launch working directory, omits native `delegate` in favor of ACP delegation, and omits `compact_context` where the harness cannot run `/compact` under tool replacement. Long-running full-mode tool calls stream MCP progress notifications over the relay instead of timing out after a fixed 30-second window, image reads return MCP image content directly, and structured Evener `ToolState` (file diffs, shell exit codes, background job metadata, and structured `ask_user` cards) merges into both live `ToolCallEnd` events and saved transcript rows (correlated by `claudecode/toolUseId` when present, with per-tool FIFO fallback) so Web and mobile clients render native Evener tool cards alongside ACP observation metadata.

Full-mode roots also load Evener plugins, plugin skills, and plugin hooks (`PreToolUse`, `PostToolUse`, `SessionStart`) using the same plugin resolution path as native sessions:

- **Safe `SessionStart` delivery:** On a fresh launch, `SessionStart` hooks run during startup and buffer any `ModelContext` for the first user turn instead of enqueueing autonomous steering that would start a turn before the human writes. On resume, `SessionStart` (`resume`) hooks defer until the first user turn (and never run on a history-only resume). If a `SessionStart` hook returns `continue: false`, the first turn refuses cleanly without prompting the harness.
- **Interactive `ask_user`:** Interactive `full`-mode roots register `ask_user` over MCP and project `AskPending`, `PendingQuestion`, and `PendingAsk` (including paginated pending-ask reads) onto `thread/read` and status notifications; answering on a subsequent human turn, user steer, or Stop clears the pending set. Non-interactive sessions (`--non-interactive`) and delegated children omit `ask_user`.
- **Native tool-host CLI flags:** When launching `evener serve --acp-harness <id>` in `mode = "full"`, native tool-host flags (`--sandbox`, `--sandbox-net`, `--disable-memory`, `--skills-dir`, `--plugin-dir`, `--enabled-plugins`, `--plugin-root`, `--mcp`, `--mcp-config`, `--system-prompt`, `--system-prompt-append`, `--agents-doc`, `--agent`, `--non-interactive`, `--manager`, `--preload-tool`, `--code-mode`, `--tool-mode`, `--commit-provenance`) configure the tools-only host and persist across restart (with sandbox, memory, plugin, manager, and interactive choices remaining immutable on resume). Provider and LLM-loop flags (`--model`, `--reasoning-effort`, `--max-rounds`, `--context-strategy`, `--code-llm-model`, `--share-task-store`, etc.) remain refused in both modes, and tool-host flags remain refused in `traditional` mode. Passing `--sandbox` confines Evener’s tools-only execution environment while the hub’s host-level sandbox admission still refuses launching an external vendor process when the host or project requires confining the agent process itself.

Full-mode harness adapters:

- **Antigravity (`agy acp`):** Evener stages an isolated custom agent under `<sessionDir>/agy-stage` with `excludeDefaultComponents: true` and an empty `.git` boundary so target-repo instructions are not double-loaded, embeds Evener’s frozen system prompt and tool catalog, launches `agy acp` with `--agent`, `--include-default-customizations=false`, `--add-dir`, and `--dangerously-skip-permissions`, and unwraps `call_mcp_tool` calls targeting `ServerName = "evener"` back into canonical Evener tool names and arguments in live events and the saved transcript. Because `excludeDefaultComponents: true` removes `/compact`, `compact_context` is omitted for Antigravity.
- **Claude Code (`claude-agent-acp`):** Managed `claude` always passes `CLAUDE_CODE_EXECUTABLE` pointing to the operator’s resolved `claude` binary (so `evener/harness/options`, **Check connection**, traditional sessions, and full-mode launches all use the operator’s CLI rather than looking for a bundled copy beside the connector; manual `claude` entries keep the environment they configured). In `mode = "full"`, Evener negotiates ACP `clientCapabilities.session.compaction`, verifies that the connector advertises `sessionCapabilities.systemPrompt.mode.override`, sets `CLAUDE_CODE_DISABLE_CLAUDE_MDS=1` and `CLAUDE_CODE_DISABLE_AUTO_MEMORY=1`, and passes Evener’s frozen system prompt via `systemPrompt` (`mode: "override"`) along with `_meta.claudeCode.options` (`tools: []`, `settingSources: ["user"]`, `skills: []`, `settings: {"disableAllHooks": true, "autoMemoryEnabled": false, "disableBundledSkills": true, "syncClaudeAiSkills": false, "syncClaudeAiPlugins": false}`, `allowedTools: ["mcp__evener__*"]`, `extraArgs: {"strict-mcp-config": null}`) on both `session/new` and `session/resume` so user-level auth settings (`~/.claude/settings.json` `env`, `apiKeyHelper`, gateway/cloud auth) still resolve while built-in tools, Claude skills/hooks/auto-memory/`CLAUDE.md`, synced claude.ai skills/plugins, external MCP servers, and project/local settings stay disabled. Observed `mcp__evener__<tool>` calls unwrap back into canonical Evener tool names, and `claudecode/toolUseId` correlates exact Evener `ToolState` onto each tool card.
- **Pi (`pi-acp` with `pi >= 1.10.0`):** Evener probes the resolved `pi` binary before launch and fails fast with a retryable launch refusal (and reports the profile unlaunchable in `evener doctor harnesses`, flagging the Pi row and showing the warning inline in its detail sheet in Settings, cached against the resolved `pi` binary identity so inventory polling avoids re-running `pi --version` until `pi` changes on disk) when `pi` reports a version older than `1.10.0`, which lacks `pi.registerMcpServer` and `builtin:mcp`. For `pi >= 1.10.0`, Evener stages Evener’s frozen system prompt under `<sessionDir>/pi-stage/system-prompt.txt` and launches the resolved `pi` binary through a staged wrapper (`PI_ACP_PI_BIN`, `PI_ACP_SUBAGENTS=0`) passing `--no-builtin-tools --no-context-files --no-skills --no-prompt-templates --no-extensions -e builtin:mcp --tools 'mcp__evener__*' --system-prompt ...`. Observed `mcp__evener__<tool>` calls unwrap back into canonical Evener tool names, and ACP permission requests strictly targeting `mcp__evener__*` tools are auto-approved (preferring `allow_always`, falling back to `allow_once`) on both root sessions and delegated children so Evener’s sandbox and escalation surfaces remain the single approval gate; non-Evener permission requests are never auto-approved.

On harnesses that support compaction (`claude` and `pi`), root `full`-mode
sessions register `compact_context` using a two-phase turn-seam protocol gated
on the harness advertising the `compact` command in `available_commands_update`.
Calling `compact_context` schedules the request for the active turn and
instructs the model to end its turn; at the `end_turn` seam (and only when Stop
did not cancel the turn), Evener sends an internal `/compact` turn (suppressing
its chatter from user transcript rows and emitting a typed `ContextCompaction`
event) followed by an internal continuation turn carrying `note_to_self` and any
requested `reload_skills` bodies. Calling `compact_context` with empty
`note_to_self`, empty `compaction_instructions`, and omitted `reload_skills`
clears any pending note without requesting compaction (preserving an earlier
compaction request if one is already scheduled for that turn). Stop cancels the
active step and drops any pending request, and a restarted worker never runs a
request from an earlier process.

When a `full`-mode root delegates to a child harness via `children`, harnesses
that support `full` mode receive their own headless tools-only Evener host and
private `evener` MCP server (inheriting the parent’s plugins, skills, sandbox,
memory-disable, and commit-provenance settings) under Evener’s subagent tool
restrictions (omitting memory mutations, URL mutations, `manage_worktree`,
`job_watch`, `ask_user`, `compact_context`, and nested delegation); other
allowlisted harnesses run in traditional child mode. Resuming
a `full`-mode session preserves its mode. Removing `mode = "full"`
revokes calls to the tools-only hosts on resume. Saved history,
notes, links, and tasks remain readable. Delegation has a separate
grant. Remove `children` too to prevent `delegate_start` and ACP
follow-ups on resume. Reading and stopping earlier children remain
available.

### Traditional mode with Evener tools

`tools = true` offers ten tools through one private `evener` MCP
server. `notes_read` returns both notes and all links. The harness
can set the agent note and add or remove links. The human owns the
other note. `task_list` reads and changes the same task list that
the hub displays.

Memory access covers both personal and bound project pages. A
harness can disclose their contents to its provider, destroy pages,
or plant instructions that influence later sessions across projects.
Treat this grant as permission to read and write both scopes.
Traditional mode offers no separate read-only setting for memory.

If the harness requests approval, it sends `session/request_permission`.
The client returns
the human's choice through `evener/acp/permission/resolve`. The ten tools add no second
approval step. A reply can disappear after a write. The relay
never retries. Read the result back before deciding whether to
try again. See [the recovery guide](../../internal/bundled/skills/operating-evener/references/external-harnesses.md#recover-from-a-lost-reply-in-traditional-mode)
and [the worker contract](../internals/acp-tools.md).

## Delegate to another harness

List the harnesses a root may start in the same table. In Traditional
mode, `children` and `tools`
are independent: omit `tools` to grant only delegation, or omit `children` to
grant only tools. This example lets a Pi root use both and start Pi children:

```toml
[mcp.pi]
tools = true
children = ["pi"]
```

The list is that session's delegation allowlist. `delegate_start` admits one child
on the parent's live turn and answers the child id (`dlg_…`), a run receipt and
the child's thread ref (`local:<childSessionID>`). `delegate_read` pages the
child's trailing report by run, `delegate_send` delivers one follow-up to the
same child, and `delegate_stop` ends the child's current run. A child runs in
its own ACP process and records an archive under its own session id, so the root
lists it as a subagent and its thread ref reads as a conversation of its own.

A parent spends at most four children over its lifetime and keeps at most two of
them inside a run at once. A child takes one follow-up; its second generation is
its last, and the spent child closes. A start must name an allowlisted, installed
harness that the effective configuration can launch; each failure answers its own
refusal, as do a stale or unknown run receipt and a spent limit. The refusal
names the program and where to install it only when an enabled harness lacks a
program it needs; every other not-installed refusal carries no install step.
A refusal writes no record. A child that
ended without advertising ACP `session/resume` cannot be resumed after its
process exits, so the follow-up is refused and the child stays closed.

A child that fails to start settles its run failed. The reason is the failure
class and the text is the diagnostic's summary, which the parent reads with
`delegate_read`. The harness's own output stays in the host record.

Managed Pi disables Atrium’s own subagents. In `traditional` mode, Evener hands
a delegated child no MCP servers, even when the child uses the same profile as
the parent. In `full` mode, only children with a
[supported adapter](../../cmd/evener/serve_acp_delegates.go) receive
a private `evener` MCP server backed by a non-interactive tools-only
Evener host. On resume, a root can start children only from the
intersection of its saved and
current allowlists. Removing a grant still leaves earlier child reports readable.

A delegated child uses the same Stop verbs as any other delegate. Ending one run
settles it `cancelled` with reason `parent_interrupt` and leaves the child
resident for a later follow-up. Ending the child permanently cancels its run,
closes its process and closes its resumability within one five-second stop
budget. A worker restart keeps a resumable child re-enterable: the resumed owner
reaps the child's recorded vendor process group before reopening its archive,
and a follow-up re-establishes the vendor session only when the child advertised
resume. A child with a durable deletion tombstone stays deleted: reconciliation
ends any vendor group it still claims and recreates no archive or metadata.
Reopening a root or child archive whose tombstone remains refuses with the
deletion marker before creating a session directory. A
child a crash left inside a run settles as failed/unavailable instead, and
closes when its harness cannot resume.

Deleting a session tree that holds ACP children marks the tree deleting first,
reaps each child's recorded vendor process group, and requires that reaping to be
confirmed before any file is unlinked. Children are removed before the root, and
a partially deleted tree retries from its durable markers. A hub that cannot
confirm a child's exit keeps the tree and reports the retry rather than leaving
an orphaned harness process.

## Route and recover a thread

In AppWire, ask the selected host for `evener/harnesses/list`. In `thread/start`, `source` names the host and `harness` names a profile on that host. For example, `{"source":"buildbox","harness":"pi","cwd":"/work/widget"}` requests Pi on buildbox. Clients select IDs, never arbitrary commands or environment values. A missing profile does not select native Evener or another host.

`evener/harness/options` reports one harness's advertised options.
The [hub](../../cmd/evener-hub/app_harness_options.go) checks the
installation fingerprint. On a cache miss it tries to start the
harness. The [probe](../../internal/acpclient/options.go) initializes
the connection and asks for `session/options` only if the harness
advertises `sessionCapabilities.options`. Otherwise the hub can cache
an empty list. The probe opens no session and sends no prompt.

A successful connection check and a fresh launch without explicit
initial options can refresh the cache. A launch with overrides skips
that write to keep the overrides out of the next draft. A cache write
failure leaves the live answer available.

If the selected harness disappears, the web and phone keep your draft. Check the installation and `acp-harnesses.toml` on that host, then retry discovery. You can also choose Evener to start a native session, even if the optional ACP registry is malformed. A text-only draft with Evener already selected can start on the same host if the harness list fails to load. A draft with a different harness or an attachment still needs confirmation from the host.

If the harness asks you to sign in before it creates a conversation, sign in on the workspace host and submit the draft again. If Evener cannot confirm whether the conversation was created, it keeps the outcome uncertain rather than creating a second thread automatically.

When the harness asks permission, the session appears in **Needs You** on both the workspace host and a connected hub. The connected session list says a decision is pending; open the conversation to see the harness's actual choices. The approval indicator clears on both hubs when no request remains.

Foreign threads support text turns, observed text and tool activity, Stop,
queueing and steering, and permission choices the harness actually offers.
Closing a client never grants permission. The web and phone composers accept
text only. They pass a leading slash through: `/goal inspect the project` is a
prompt for the harness. Use the session menu for Evener actions. If a draft
already contains an attachment, it stays visible until you remove it; then you
can send the text. Active input offers Queue and Steer: a queued message opens
the next turn after the harness finishes its current one, and a steer goes in at
the same boundary: in the prompt of the message queued before it, or in one of
its own ahead of the messages queued after it. A fresh start, queue, steer, drain or promote
releases any Stop holds; Stop parks both the queue and pending steering until
then. Native goals, jobs, and actions outside the harness's observed surface
are outside this contract, and an opted-in root gains the MCP tools and
delegation described above. Evener does not implement ACP client filesystem,
terminal, or credential callbacks for the harness.

If Evener receives a confirmed final answer and the harness then exits, the turn stays complete. The owner keeps the answer readable and disables Send for that session. If the ACP connection closes before the SDK confirms the result, the owner records the outcome as unknown and does not retry the prompt.

On the phone, Stop takes the place of Send while the harness is working and the draft is empty. Once the worker accepts Stop, it carries out the request even if the client disconnects. Retrying that Stop cannot cancel a later turn. If Stop times out, the worker retires the harness and disables Send. It preserves a confirmed turn result and records an unknown outcome when no result was confirmed. After the worker exits, `evener/mutation/status` can still return receipts for accepted sends and Stops without starting the harness.

If the owner cannot save the end of a turn, it shuts down the harness and keeps serving the saved thread. It returns receipts for earlier turns from the saved journal. It withholds receipts for the uncertain turn and never resends its prompt. The same applies when the owner cannot save a turn's admission before dispatch: the harness is retired, the prompt never reaches it, earlier receipts stay readable, and the uncertain send is withheld.

If the journal write fails while handling Stop, the owner shuts down the harness. Earlier turns and their receipts stay readable; the owner withholds the uncertain turn and Stop receipts.

If the owner exits after saving a send but before recording its text in history, the saved receipt stays pending. The client keeps its copy. A send whose text is not in history was never given to the harness: it keeps waiting and runs once, in its order, when the thread is resumed. If a Stop had named it, reopening the store restores its text from the journal as an interrupted turn instead. In both cases retrying the same mutation ID does not dispatch another prompt.

Long assistant replies are saved in segments. Tool fields larger than 256 KiB are shown as previews or marked as omitted; the harness still receives its original inputs and results. Once a completed tool is saved, it no longer counts against the buffer. If an unfinished tool holds up history, the worker can retain up to 128 tool calls and 384 rows while it waits. Crossing either limit interrupts the harness and preserves the history already written.

The detached owner can keep running while a hub reconnects. You can read a saved thread on the web or phone without starting the harness. Choose **Resume harness** to continue. If the harness had exited, the thread still shows why. If its profile or executable is missing, the thread stays readable. Restore the installation on the same host, then choose **Resume harness** again. The native CLI’s `--resume`, `--resume-last`, and `--resume-with` leave ACP sessions untouched.

Resuming leaves a parked queue and parked steering unsent. Once the owner can
accept new input, choose a fresh start, queue, send or steer, or choose
**Retry** on that message in the web workspace (including iPhone), or **Send
now** in the retained native client. You can also leave the message parked and
compose a new one. A fresh turn carries the parked steering with its own text,
then the parked queue opens the following turn.

If the owner process is gone, only an advertised, successful stable ACP `session/resume` can restore the vendor session. History records what Evener observed; it cannot reconstruct the vendor's model context. When a resume cannot restore, the conversation shows the harness's own explanation in the composer's place, with the [saved diagnostic](#diagnose-a-harness-that-will-not-start) beside it, and stays read-only; nothing in that thread can reach the failed generation. Only a thread that runs an external harness shows this explanation: a native session's failed turn is explained by its own transcript. A harness turn that ends as failed while its harness goes on serving shows none either. On an opted-in root, saved notes, links and tasks stay visible, and a human can still edit the notes or remove a saved link. If a send reached disk but delivery or its outcome is uncertain, Evener never replays it automatically. Evener ends the harness's process group when it learns the owner died without teardown, so a crashed worker does not leave harness processes running in the workspace. Read the thread, inspect any workspace side effects, and start a distinct thread when the old session cannot resume.

Evener's rename and fork actions refuse a saved ACP thread so its history stays read-only. If its owner journal is missing or unreadable, the refusal says the history is read-only because of that journal and carries the journal diagnostic for the operator; the saved history remains readable, and starting a new thread is the recovery when the owner cannot restore the session.
