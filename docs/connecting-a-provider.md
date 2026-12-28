# Connect a model

Give Evener access to a model with an API key, a subscription, a cloud account or your own server. Do this before your first session, and again for each provider you add.

Connect on the host that will run your session. In a browser connected to a remote hub, that's the hub's machine, and `localhost` means that machine.

| What you have | Go to |
| --- | --- |
| An API key (Anthropic, OpenAI, Gemini, OpenRouter and others) | [API key](#api-key) |
| A ChatGPT/Codex or GitHub Copilot subscription | [Subscription](#subscriptions) |
| Claude Code or an eligible Google Antigravity account | [External harnesses](external-harnesses.md) |
| Azure, Google Vertex or Amazon Bedrock | [Cloud providers](#cloud) |
| A local model server or your own gateway | [Local and custom endpoints](#custom) |
| A machine with no browser | [Command line](#cli) |

<a id="start-your-first-session"></a>
<a id="api-key"></a>

## Connect with an API key

You need a running [hub](getting-started.md) and a key from your provider.

1. Open **New session** and select **Connect provider**. If the button isn't there, this machine already has a provider. Add another under **Settings → Providers & credentials → Connect provider**.
2. Choose your provider. **Show all providers** opens the full list.
3. Paste the key itself into **API key** (the key, not an environment variable's name). **Get an API key** takes you to the provider's key page.
4. Select **Save and test**.

Evener saves the key on the host and asks the provider for its model list. When that works, the dialog closes and your draft is still there. Choose your working directory, check the model and **Access** (**Access mode** on a phone), then select **Start**. The access setting limits what tools can do; instructions in your task don't.

<a id="subscriptions"></a>

## Sign in with a subscription

Evener offers two native subscription sign-ins. Direct Anthropic, OpenAI and Gemini API connections use separately billed API keys.

- **ChatGPT/Codex:** choose **OpenAI Codex**. It's a separate connection from **OpenAI**, which takes an API key.
- **GitHub Copilot:** choose **GitHub Copilot**. It takes no API key.

Select **Sign in** and follow the prompts. Copilot setup requires at least one supported model enabled in Evener and available to your account.

To use **Claude Code** or **Google Antigravity**, connect the agent as an [external harness](external-harnesses.md):

1. Install the vendor's CLI on the session host. Make sure it's on the hub service's `PATH`.
2. Open **Settings → Agent setup → External harnesses**, choose the host and agent, and install the connector if offered. Claude Code needs a connector. Antigravity connects directly. Select **Enable** if needed.
3. On that host, sign in as the user who runs the hub: `claude auth login` for Claude Code or `agy acp --login` for Antigravity. Antigravity requires an eligible Google account. A Gemini API key or subscription alone doesn't grant access.

<a id="other-access-routes"></a>
<a id="cloud"></a>

## Cloud providers

Choose **Show all providers** and pick your cloud provider. Fill in what the form asks for, such as a name, endpoint URL, key or credential JSON, and fields like `GOOGLE_VERTEX_PROJECT`. Then select **Save and test**.

Vertex also accepts the Application Default Credentials already on the host. Azure addresses models by your deployment names, and each deployment usually needs its own entry in `providers.toml`. See [cloud transports](llm-providers.md#cloud-transports-azure-bedrock-vertex).

**All connection settings** holds the less common options, such as protocol and credential header.

<a id="custom"></a>

## Local and custom endpoints

For Ollama, follow [using Evener with Ollama](ollama.md). A local server needs no API key.

For another OpenAI-compatible server or gateway, choose **Custom endpoint** and enter its URL and any key it needs. The Evener host must be able to reach it. An empty optional key means Evener uses whatever the host already has for it, so authentication may still be sent.

<a id="connect-from-the-cli"></a>
<a id="cli"></a>

## Connect from the command line

### Subscriptions

```sh
evener openai login
evener openai status
```

```sh
evener github-copilot login
evener github-copilot status
```

`login` prints a URL and a code. For OpenAI on a desktop it opens your browser instead; `evener openai login --device` forces the code. GitHub Copilot needs a github.com account.

`status` reads the saved sign-in only. `logout` deletes the local record, and for GitHub Copilot it doesn't revoke access in your GitHub account. Add `--instance` to use a different connection name.

### API keys

Set the provider's variable, such as `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`, with your secret manager. Keep literal keys out of shell history and command arguments. If a service runs Evener, restart it after changing its environment. [Environment variables](environment-variables.md#public-settings) lists every variable.

Then check what Evener sees:

```sh
EVENER_OFFLINE=1 evener providers list
EVENER_OFFLINE=1 evener models inspect openai/gpt-5.6
```

`EVENER_OFFLINE=1` stops the models.dev catalog refresh. `evener models inspect` still asks a configured instance for its live model list when it can; neither command sends a model prompt. `evener providers list --check` asks each provider for its model list.

### Custom gateway

```sh
evener providers add work --base openai \
  --base-url https://gateway.example.com/v1 \
  --api-key-env WORK_API_KEY --no-probe
```

Use your gateway's URL, and set `WORK_API_KEY` through your secret manager. A connection pointed at a different endpoint doesn't pick up the vendor's key variables. Without `--no-probe`, this command sends requests to the endpoint.

## What a passed test proves

**Save and test**, **Test again**, and **Test credentials** (in a connection's settings) ask the provider for its model list. Nothing is generated. A pass shows the endpoint accepted the request. It doesn't show that your account can generate, that your quota or billing is in order, or that a model can use tools.

If Copilot accepts your credentials but no models are available, guided setup stays open. Check which models your account can access, then open **Models** in the connection's settings.

- If you see a supported model you can use, turn it on.
- If you turned off every model and the list is now empty, open the hub host's `providers.toml` (normally `~/.config/evener/providers.toml`). Under one supported model's `[providers.<name>.models."<model-id>"]` heading, remove only `disabled = true`. Save the file, let the hub reload it, then select **Refresh live models**.

Test the connection again. **Continue without verification** is for providers that can't run a check. Copilot has no such option.

To find out whether a model can generate, run a small read-only task in a project with a README. This calls the model, so it may cost money:

```sh
evener --sandbox read-only --model provider/model "summarize the README"
```

<a id="repair-or-return"></a>

## If saving or testing fails

A failed save keeps what you typed. A failed test keeps the saved access: read the error, check the endpoint and which key is in use, fix it and select **Test again**.

If the endpoint or key changes while you're setting up, the dialog asks you to review the new destination before contacting it.

Cancelling doesn't undo what's already saved, and a sign-in you cancel can still complete. To discard it, remove it under **Settings → Providers & credentials**. That screen is also where you edit, rename, sign out or replace a key.

## Defaults, model switches and refresh

Open a connection in **Settings → Providers & credentials**.

- **Save** applies edits to connection fields such as the name and endpoint. It stays disabled if you only switch models on or off. Each switch saves immediately. If it fails, the switch shows the saved state and the error appears next to it.
- **Refresh live models** asks the provider for its current list. For example, Codex may show a cached list or the bundled catalog before a new model appears. Evener doesn't poll the account. A failed refresh shows an error next to the control and leaves connection edits alone.
- **★ make default** chooses the provider instance for model names without a provider. To [change models in one session](llm-providers.md#choose-a-model), use its composer instead.

Keys are stored in `~/.config/evener/credentials.toml`. For which source wins, see [credential resolution](llm-providers.md#credential-resolution-order). Next: [daily work](daily-work.md).
