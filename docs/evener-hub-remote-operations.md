# Remote machines

Run Evener on another machine, on its own or managed from the hub you already use. Sessions run where the code is: files, commands, provider keys and saved history all belong to that machine, not to your laptop.

## Just one remote machine

Install Evener there ([Your first task](getting-started.md)), run `evener hub`, and tunnel to it from your laptop:

```sh
ssh -N -L 9180:127.0.0.1:9180 you@hubmachine
```

Open the sign-in link from the remote machine in your laptop's browser. If port 9180 is busy on your laptop, use `-L 19180:127.0.0.1:9180` and change the port in the link. Then [connect a model](connecting-a-provider.md) on that machine.

For other ways in, see [Reach it from another device](evener-hub.md#reach-it-from-another-device).

## Manage several machines from one hub

Each machine needs to accept SSH from your hub's machine, and needs your code and tools. Your hub can install Evener there.

1. Open **Settings → Hosts** and select **Add host**.
2. Enter a name and the SSH address, such as `you@buildbox`. Set **Key path** if SSH needs a particular key.
3. Choose **Add & provision** to copy your setup across, or **Add only**.
4. Select **Connect** if the host isn't connected.

Pick the host when you start a session. Its existing sessions appear beside your local ones, and sending a message to a stopped one resumes it.

Check which host is selected before you save a key or trust a project's settings: they're stored on that machine.

**Provisioning copies secrets.** **Add & provision**, or **Provision** on a host, can copy your stored API keys, provider settings, plugins, MCP servers, skills and personal instructions to the host. It shows the list first. Copy only to a machine you trust with those keys. It doesn't overwrite what's already there unless you tick it, and you sign in to Codex again on the host.

You can also write hosts into `hub.toml`:

```toml
[[hosts]]
name = "buildbox"
ssh = "you@buildbox.example"
roots = ["/srv/projects"]
```

The hub rewrites this file when you change hosts in Settings, and drops your comments.

<a id="update-selected-remote-hubs"></a>

## Update a host

**Connect** leaves a working Evener on the host alone, even if its version differs from yours. It installs one if there's none and upgrades one that's too old. If the host is *newer* than your hub, update your hub.

To bring a host up to date:

1. Open **Settings → Hosts**, choose the host and select **Deploy**.
2. Read the version it will install and whether it restarts the host's hub.
3. Confirm, and follow progress on the host's panel.

On iPhone, use **Settings → Manage hub → Manage hosts and updates → Update hubs**.

If the connection drops partway, the install may still have happened. Look at the host's operation status before you try again.

Running sessions keep their old version until you **Shut down** each one and resume it.

Start your hub with `--no-deploy` if it must never install anything on hosts.

## Update your own hub

See [Upgrade the hub](evener-hub.md#upgrade-the-hub). Updating or backing up your hub does neither for your hosts.

<a id="remote-manager-and-input-support"></a>

## Managers on remote machines

A [Manager](automation.md#manager-sessions) uses the hub where it runs, wherever you view it from. A Global Manager can supervise sessions on that hub and its connected hosts, including Project Managers. A native Global Manager with delegation enabled can also start independent workers on those hosts.

A Project Manager can supervise an ordinary session on a connected host when both hubs group the checkouts under the same recorded repository. Matching directory names alone don't qualify. To schedule work in that remote session, give the Manager its session link. The schedule stays on the Manager's hub.

On either side of a direct connection, sessions with peer tools can see what sessions on the other hub are working on and send them messages. External harnesses need full mode (`mode = "full"` under `[mcp.<id>]`) to receive messages. A traditional ACP session can appear in the list but can't receive messages, even with `tools = true`.

A message can wake a session, but it can't run commands, approve anything or answer a question for you. To turn this off, set `peer_messaging = false` in `hub.toml` on either machine and restart that hub.

Connected hubs identify each other, but anyone holding a hub's token has full access to that hub. Connect only machines and people you trust.

<a id="when-a-host-wont-connect"></a>

## When a host won't connect

The host's panel says what failed, with more under **Technical details**.

| What you see | What to do |
| --- | --- |
| SSH authentication failed or host unreachable | Check that `ssh you@host` works from the hub's machine, as the hub's user. Fix the address or **Key path**. |
| SSH host key problem | Make sure it's really your machine, then update `known_hosts` for the hub's user. A changed key is always refused. |
| Host is newer than your hub | Update your hub. |
| Host's Evener is too old to manage | Upgrade it on the host and restart its hub. |
| Deploy refused: no build for this platform, or a modified hub build | Run a release build on your hub, or see the reference below. |
| A model is missing only on the host | Connect the provider on that host. |
| Settings changed on the wrong machine | Check the host selector and save again. |

If a tunnel refuses the connection, check that the remote hub is running and that the local port is free. If the browser says unauthorized, you're using another hub's link or token. More in [Troubleshooting](troubleshooting.md).

Deploy options, host fields and error codes are in the [remote host reference](../internal/bundled/skills/operating-evener/references/remote-hosts.md).
