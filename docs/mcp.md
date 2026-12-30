# MCP servers

Connect an MCP (Model Context Protocol) server to give Evener tools it doesn't have, such as access to a service you use or your own program.

A local server is a program that runs on your machine. A remote server receives what the agent sends it, and your sandbox doesn't limit what it does with that. Local servers authorized at launch [keep network access](sandboxing.md#hooks-and-mcp-under-a-sandbox) even when you turn off network access for the agent. Add only servers you trust.

A repository can list servers in its own `.evener/mcp.json`. Evener skips that file during automatic discovery until you [approve it](#approve-a-projects-servers).

<a id="connect-a-local-server"></a>

## Connect a server

Give Evener the server's install instructions or address. For example, ask

> Add the MCP server at https://mcp.example.com/mcp for this project. Show me the config before saving it.

Choose where to save the entry.

- `~/.config/evener/mcp.json` for all your projects.
- `.evener/mcp.json` at the repository root for one project.

```json
{
  "mcpServers": {
    "service": {
      "type": "http",
      "url": "https://mcp.example.com/mcp"
    }
  }
}
```

Use `http` for streamable HTTP, `sse` for older event streams, or `command` and an optional `args` array for a local program. Keep tokens out of the file. Use an environment variable such as `${MY_MCP_TOKEN}` on the session host.

To add an existing file to your defaults, open **Settings → Extensions → MCP servers** and add its absolute path under **MCP config files**. For one command, pass `--mcp-config FILE`. [Plugins](plugins.md) can also supply servers.

Review a file before adding it yourself. A `$(...)` expression in a file you select can run a command on the host even during a status check. Approve project files as described below, then start a new session.

<a id="approve-a-projects-servers"></a>

## Approve a project's servers

Review every command, argument, address, and header in `.evener/mcp.json`. Open **Project settings**, find `mcp.json` and select **Trust this file**. From a terminal, run `evener mcp trust` in the project and follow what it prints.

The same goes for an MCP config file that only the project's [launch settings](configuration.md#trust-a-repositorys-settings) name in `mcp_configs`. Check every listed path. If several files have identical contents, one approval covers them together. A session leaves out the ones you haven't approved and says so.

A session saved by an older version of Evener has no record of who named its MCP config files. When it resumes, any of them inside the project needs approval. For one you chose yourself, name it again in your own settings or with `--mcp-config` when you resume, and it loads without asking.

Project files reject `$(...)` command expressions. If you add a path yourself, Evener treats the file at that path as yours. This skips the separate approval for files named through `mcp_configs` and allows command expressions. A file inside the project that you chose in **New session** can keep that status when you resume. This choice doesn't record project approval.

For a one-time choice, remove the path from **Advanced → MCP config files** before you start another session. The browser can reuse the draft for the same directory, including the path you selected.

Approval covers the exact contents of a project file. Changes to a program it runs don't prompt for approval. In a script or CI job, where nobody can approve it, add `--trust-project-mcp` to accept the files for that run.

## Sign in

A server that needs sign-in to connect shows `needs_auth` and offers no tools yet. If it asks for sign-in later, you may still see its tools.

1. Open **Settings → Extensions → MCP servers** and choose **Sign in** on the server.
2. Approve in the tab that opens. You land on a `127.0.0.1` page that fails to load. That's expected.
3. Copy that page's full address and paste it into the dialog.

A running session picks up the sign-in at its next step. From a terminal, use `evener mcp login <server>`, and `evener mcp logout <server>` to sign out. For a server given by a command-line flag, pass the same flag to these commands.

Tokens are kept on the session's machine and shared by all your sessions there. Removing a server from the config doesn't delete its token, so sign out first.

<a id="tool-names-failures-and-teardown"></a>

## Check that it works

Run `evener mcp status` in the project, or open **MCP servers** in Settings. Check the warnings for [unapproved launch settings](configuration.md#trust-a-repositorys-settings). If a project or plugin variable is missing, check the project's launch environment. These checks can see fewer variables than a running session.

An `available` local server passed a command lookup. The check doesn't start it. An `available` remote server completed a handshake. Either can still fail a tool call.

Ask the agent to perform a harmless operation and verify the result. Evener names a direct call `server__tool` and changes hyphens to underscores. In Code Mode, look inside `run_code` for a call such as `tools.example__echo`. Expand a direct MCP call in the web transcript. The standard view shows arguments above output. Some tools have a custom view with output alone. When available, **Copy arguments** preserves the original text, including large numbers that the display may round. Check for secrets before sharing it.

Each server gets 10 seconds to connect and list tools. The session can start without it and try again as work continues. If a connection drops during a call, Evener can reconnect and repeat that call once.

**Check the service before repeating an operation that changes data.** An interrupted call may have taken effect even if Evener received no reply.

## Turn it off

Remove the server's entry and start a new session. Check for another entry with the same name. Removing an override can bring back the earlier server.

## Try it with the example server

This [echo server](examples/extensions/mcp-server/main.go) contacts nothing. You need Go and the [example checkout](getting-started.md#optional-disposable-exercise). If you deleted it, run `git clone --depth 1 https://github.com/prime-radiant-inc/evener.git evener-docs`. From that directory, build the server and check that Evener can find it.

```bash
example_dir=$(mktemp -d)
go build -o "$example_dir/echo-server" ./docs/examples/extensions/mcp-server
export EVENER_EXAMPLE_MCP_SERVER="$example_dir/echo-server"
evener mcp status --mcp-config ./docs/examples/extensions/mcp.json
```

Look for `name=example transport=stdio status=available`. This checks
that Evener found the command. To test a call, replace `provider/model`
with a configured model and run this in the same shell. The request
may cost money. Verbose events can contain private data.

```bash
evener --verbose --tool-mode direct --model provider/model --mcp-config ./docs/examples/extensions/mcp.json \
  'Call example__echo with message "extension check", then report the result.'
```

On standard error, find the JSON event with `kind` set to
`TOOL_CALL_END` and `data.tool_name` set to `example__echo`.
Check that `data.output` equals `extension check` and that
`data.error` is absent. The agent can repeat the message in
its answer without ever calling the server.

Afterwards, delete the directory in `$example_dir` and run
`unset EVENER_EXAMPLE_MCP_SERVER`.

Fields, precedence and server states are in the [MCP reference](../internal/bundled/skills/operating-evener/references/mcp.md).
