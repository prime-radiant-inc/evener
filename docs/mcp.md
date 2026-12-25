# MCP servers

Connect an MCP (Model Context Protocol) server to give Evener tools it doesn't have, such as access to a service you use or your own program.

A local server is a program that runs on your machine. A remote server receives what the agent sends it, and your sandbox doesn't limit what it does with that. Add only servers you trust.

A repository can list servers in its own `.evener/mcp.json`. They don't start until you [approve the file](#approve-a-projects-servers).

<a id="connect-a-local-server"></a>

## Connect a server

Ask Evener, with the server's install instructions or address:

> Add the MCP server at https://mcp.example.com/mcp for this project. Show me the config before saving it.

You'll get an entry in one of these files:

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

Check the command or address, and keep tokens out of the file. Refer to them as `${MY_MCP_TOKEN}` and set that variable on the machine that runs the session (for the web app, where the hub starts). A `$(...)` in your own config runs as a command.

Start a new session. For a project file, approve it first.

You can also add servers under **Settings → Extensions → MCP servers**, with `--mcp-config FILE`, or through a [plugin](plugins.md).

<a id="approve-a-projects-servers"></a>

## Approve a project's servers

Servers in `.evener/mcp.json` run on your machine, so read the file before you approve it. Open **Project settings**, find `mcp.json` and select **Trust this file**. From a terminal, run `evener mcp trust` in the project and follow what it prints.

The same goes for an MCP config file inside the project that the project's [launch settings](configuration.md#trust-a-repositorys-settings) name in `mcp_configs`. Each file is listed under its own path, and you can approve any of them on its own. A session leaves out the ones you haven't approved and says so.

A session saved by an older version of Evener has no record of who named its MCP config files. When it resumes, any of them inside the project needs approval. For one you chose yourself, name it again in your own settings or with `--mcp-config` when you resume, and it loads without asking.

These files can't use `$(...)` to run a command.

Any change to a file needs a new approval. A change to a program it runs doesn't. In a script or CI job, where nobody can approve it, add `--trust-project-mcp` to accept the files for that run.

## Sign in

Remote servers that use OAuth show `needs_auth` and offer no tools until you sign in.

1. Open **Settings → Extensions → MCP servers** and choose **Sign in** on the server.
2. Approve in the tab that opens. You land on a `127.0.0.1` page that fails to load. That's expected.
3. Copy that page's full address and paste it into the dialog.

A running session picks up the sign-in at its next step. From a terminal, use `evener mcp login <server>`, and `evener mcp logout <server>` to sign out. For a server given by a command-line flag, pass the same flag to these commands.

Tokens are kept on the session's machine and shared by all your sessions there. Removing a server from the config doesn't delete its token, so sign out first.

## Check that it works

Run `evener mcp status`, or look at **MCP servers** in Settings. For a local server, `available` only means the program was found. The real test is to ask the agent to use a tool and see the call in the conversation, named `server__tool`. A reply without a call proves nothing.

Both also name a project launch settings file that is left out because you haven't [approved it](configuration.md#trust-a-repositorys-settings), if it could add or change servers.

If it doesn't connect, ask Evener why. A server has 10 seconds to start.

**A failed or interrupted call may still have happened.** Check the service before repeating anything that changes data.

<a id="tool-names-failures-and-teardown"></a>

## Turn it off

Remove the server's entry and start a new session. There's no per-server disable switch.

## Try it with the example server

This [echo server](examples/extensions/mcp-server/main.go) contacts nothing. You need Go and the [example checkout](getting-started.md#optional-disposable-exercise). If you deleted it, run `git clone --depth 1 https://github.com/prime-radiant-inc/evener.git evener-docs`. From that directory:

```bash
example_dir=$(mktemp -d)
go build -o "$example_dir/echo-server" ./docs/examples/extensions/mcp-server
export EVENER_EXAMPLE_MCP_SERVER="$example_dir/echo-server"
evener --model provider/model --mcp-config ./docs/examples/extensions/mcp.json \
  'Call example__echo with message "extension check", then report the result.'
```

Expect `[tool] example__echo: done`. This calls your model provider, which may cost money. Afterwards, delete the directory in `$example_dir`.

Fields, precedence and server states are in the [MCP reference](../internal/bundled/skills/operating-evener/references/mcp.md).
