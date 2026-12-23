# Connect a model

Give Evener access to a model with an API key, a subscription, a cloud account or your own server. Do this before your first session, and again for each provider you add.

Connect on the host that will run your session. In a browser connected to a remote hub, that's the hub's machine, and `localhost` means that machine.

| What you have | Go to |
| --- | --- |
| An API key (Anthropic, OpenAI, Gemini, OpenRouter and others) | [API key](#api-key) |
| A ChatGPT/Codex or GitHub Copilot subscription | [Subscription](#subscriptions) |
| Azure, Google Vertex or Amazon Bedrock | [Cloud providers](#cloud) |
| A local model server or your own gateway | [Local and custom endpoints](#custom) |
| A machine with no browser | [Command line](#cli) |

<a id="start-your-first-session"></a>
<a id="api-key"></a>

## Connect with an API key

You need a running [hub](getting-started.md) and a key from your provider.

1. Open **New session**.
2. Select **Connect provider** and choose your provider. **Show all providers** opens the full list.
3. Paste the key itself into **API key** (the key, not an environment variable's name). **Get an API key** takes you to the provider's key page.
4. Select **Save and test**.

The **Connect provider** button shows only while the host has no usable provider. To add another, go to **Settings → Providers & credentials → Connect provider**.

Evener saves the key on the host and asks the provider for its model list. When that works, the dialog closes and your draft is still there. Check the model and **Effective access**, then select **Start**. The access setting limits what tools can do; instructions in your task don't.

<a id="subscriptions"></a>

## Sign in with a subscription

Claude, ChatGPT, Gemini and GitHub Copilot subscriptions don't include separately billed API access. Claude and Gemini connect with an API key. For ChatGPT/Codex and GitHub Copilot, sign in:

- **ChatGPT/Codex:** choose **OpenAI Codex**. It's a separate connection from **OpenAI**, which takes an API key.
- **GitHub Copilot:** choose **GitHub Copilot**. It takes no API key.

Select **Sign in**, then follow the code and link the dialog shows. What you can use depends on your account and the provider's terms. Copilot setup completes only if your plan includes at least one model Evener can use.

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

Neither makes a model request. `evener providers list --check` asks each provider for its model list.

### Custom gateway

```sh
evener providers add work --base openai \
  --base-url https://gateway.example.com/v1 \
  --api-key-env WORK_API_KEY --no-probe
```

Use your gateway's URL, and set `WORK_API_KEY` through your secret manager. A connection pointed at a different endpoint doesn't pick up the vendor's key variables. Without `--no-probe`, this command sends requests to the endpoint.

## What a passed test proves

**Save and test** and **Test again** ask the provider for its model list. Nothing is generated. A pass shows the endpoint accepted the request. It doesn't show that your account can generate, that your quota or billing is in order, or that a model can use tools.

To find out, run a small read-only task in a project with a README. This calls the model, so it may cost money:

```sh
evener --sandbox read-only --model provider/model "summarize the README"
```

If a provider can't list models, the dialog offers **Continue without verification**, which saves the connection untested. GitHub Copilot has no such option.

<a id="repair-or-return"></a>

## If saving or testing fails

A failed save keeps what you typed. A failed test keeps the saved access: read the error, check the endpoint and which key is in use, fix it and select **Test again**.

If the endpoint or key changes while you're setting up, the dialog asks you to review the new destination before contacting it.

Cancelling doesn't undo what's already saved, and a sign-in you cancel can still complete. To discard it, remove it under **Settings → Providers & credentials**. That screen is also where you edit, rename, sign out, replace a key or set the default.

Keys are stored in `~/.config/evener/credentials.toml`. For which source wins, see [credential resolution](llm-providers.md#credential-resolution-order). Next: [daily work](daily-work.md).
