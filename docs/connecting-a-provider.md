# Connecting a provider

This page gets Evener access to a model, whether you have an API key, a subscription, a cloud account or a local server. You need it before your first session and whenever you add another provider.

Connect on the host that will run your session. In a browser connected to a remote hub, that is the hub's host, and `localhost` means that machine.

| How do you get access to a model? | Go to |
| --- | --- |
| An API key (Anthropic, OpenAI, Gemini, OpenRouter and others) | [Connect with an API key](#api-key) |
| A ChatGPT/Codex or GitHub Copilot subscription | [Sign in with a subscription](#subscriptions) |
| Azure, Google Vertex or Amazon Bedrock | [Cloud providers](#cloud) |
| A local model server or your own gateway | [Local and custom endpoints](#custom) |
| A machine with no browser | [Connect from the CLI](#cli) |

<a id="start-your-first-session"></a>
<a id="api-key"></a>

## Connect with an API key

You need a running [hub](getting-started.md) and a key from your provider.

1. Open **New session**, choose a working directory and, if you like, write your task.
2. Select **Connect provider**, then choose a provider. The button shows only while the host has no usable provider. To add another, use **Settings → Providers & credentials → Connect provider**. **Show all providers** opens the full list with search.
3. Paste the key itself into **API key**, not the name of an environment variable. **Get an API key** takes you to the provider's key page.
4. Select **Save and test**.

Evener saves the key on the host and asks the provider for its model list. When that works, the dialog closes and you are back at your draft, with your directory, task and attachments intact.

If you haven't picked a model, Evener selects the provider's default when the live list identifies one. Otherwise choose a model yourself. Check the model and **Effective access**, then select **Start**. Connecting a provider never starts a session. The access setting limits what tools can do; instructions in your task don't.

<a id="subscriptions"></a>

## Sign in with a subscription

Claude, ChatGPT, Gemini and GitHub Copilot subscriptions don't include separately billed API access. Claude and Gemini connect with an API key. For ChatGPT/Codex and GitHub Copilot, sign in:

- **ChatGPT/Codex:** choose **OpenAI Codex**. This is a separate connection from **OpenAI**, which takes an API key.
- **GitHub Copilot:** choose **GitHub Copilot**. It takes no API key.

Select **Sign in**, then follow the code and verification link the dialog shows. Availability depends on your account and the provider's terms.

For Copilot, setup completes only if your account offers at least one model Evener can use. If it doesn't, sign in again or use an account whose plan includes a supported model.

<a id="other-access-routes"></a>
<a id="cloud"></a>

## Cloud providers

Choose **Show all providers** and pick Azure, Vertex, Bedrock or another cloud provider. Fill in what the form asks for. This can include a name, the endpoint URL, a key or credential JSON, and fields labelled with environment variable names, such as `GOOGLE_VERTEX_PROJECT` and `GOOGLE_VERTEX_LOCATION`. Then select **Save and test**.

Vertex accepts credential JSON or the Application Default Credentials already on the host. Azure addresses models by your deployment names, and each deployment usually needs its own row in `providers.toml`. See [cloud transports](llm-providers.md#cloud-transports-azure-bedrock-vertex) for each provider's variables and limits.

**All connection settings** holds the less common options: protocol, surface, template variables, API key environment variable, credential header and, for Codex, the client version.

<a id="custom"></a>

## Local and custom endpoints

For Ollama, follow [Using Evener with Ollama](ollama.md). No API key is needed for a local server.

For another OpenAI-compatible server or gateway, choose **Custom endpoint** and enter its URL and any key it requires. The server must be reachable from the Evener host. Leaving an optional key empty means "use whatever the host already resolves"; it does not turn authentication off.

<a id="connect-from-the-cli"></a>
<a id="cli"></a>

## Connect from the CLI

### Subscriptions

```sh
evener openai login
evener openai status
```

```sh
evener github-copilot login
evener github-copilot status
```

`login` prints a URL and a code, or opens your browser for OpenAI when it finds a graphical session. Force the code flow on a headless machine with `evener openai login --device`. GitHub Copilot always uses the code flow, on a github.com account.

`status` reads the saved sign-in only. `logout` deletes the local record; `evener github-copilot logout` does not revoke access in your GitHub account. A running hub picks up GitHub Copilot sign-ins and sign-outs made this way without a restart. To use a different instance name, pass `--instance`.

### API keys

Set the provider's variable, such as `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`, using your secret manager. Keep literal keys out of shell history and command arguments. If a service runs Evener, restart it after changing its environment. [Environment variables](environment-variables.md#public-settings) lists every provider's variable.

Then check what Evener sees:

```sh
EVENER_OFFLINE=1 evener providers list
EVENER_OFFLINE=1 evener models inspect openai/gpt-5.6
```

Neither command makes a model request. `evener providers list --check` asks each provider for its model list.

### Custom gateway

```sh
evener providers add work --base openai \
  --base-url https://gateway.example.com/v1 \
  --api-key-env WORK_API_KEY --no-probe
```

Use your gateway's real URL, and set `WORK_API_KEY` through your secret manager. An instance pointed at a different endpoint does not inherit the vendor's key variables. Without `--no-probe`, this command sends requests to the endpoint.

## What a passed check proves

**Save and test** (and **Test again**) asks the provider for its model list. Your prompt is not sent and nothing is generated.

| A passed check shows | It does not show |
| --- | --- |
| The endpoint answered the model list request with this access | That generation works for your account |
| | That you have quota or billing in order |
| | That a model can use tools |

To find out, run a small read-only task in a project with a README:

```sh
evener --sandbox read-only --model anthropic/claude-opus-5 "summarize the README"
```

If a provider can't list models, the dialog offers **Continue without verification**. The connection is then saved but unverified. GitHub Copilot has no such option.

<a id="repair-or-return"></a>

## If saving or testing fails

A failed save keeps what you typed so you can retry. A failed test leaves the saved access in place: read the error, check the endpoint and which credential is in use, fix it and select **Test again**. Evener retries temporary failures on its own while the dialog is open.

If the endpoint or credential changes while you're setting up, the dialog asks you to review the new destination before it contacts the provider.

Cancelling does not undo anything already saved on the host. If you cancel during a sign-in, the sign-in can still complete and be saved. Check **Settings → Providers & credentials** if you meant to discard it, and remove it there.

## Manage existing connections

Open **Settings → Providers & credentials** to edit, rename, sign out, replace or clear a stored key, remove a connection or set the default. From the connect dialog, expand **Already configured access on this host?** and select **Manage existing connections**.

For where credentials are stored and which source wins, see [credentials and launch behavior](internals/llm-provider-config-and-launch.md) and [credential resolution](llm-providers.md#credential-resolution-order). Next, [do your daily work](daily-work.md) or use `instance/model` with the [CLI](cli.md).
