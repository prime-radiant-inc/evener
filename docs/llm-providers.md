# Providers and models

Choose which model does your work, switch between them, and know what happens at limits and what you pay. If nothing is connected yet, start with [Connect a model](connecting-a-provider.md).

<a id="the-implicit-provider-list"></a>

## What you can connect

| Kind of access | Providers |
| --- | --- |
| API key | Anthropic, OpenAI, Google Gemini, OpenRouter, Groq, xAI, Mistral, DeepSeek, Cerebras, Together AI, Z.ai, Moonshot, MiniMax |
| Coding plan key | Kimi for Coding, Z.ai Coding Plan |
| Subscription sign-in | ChatGPT/Codex, GitHub Copilot |
| Cloud account | Azure, Google Vertex, Amazon Bedrock |
| Your own server | Ollama, or any OpenAI-compatible, Anthropic-compatible or Google-compatible endpoint |

A provider appears on its own when the machine running your sessions has its key, sign-in or settings. Add others in **Settings → Providers & credentials**.

Claude, Gemini and ChatGPT subscriptions don't include API access. Claude and Gemini need an API key. ChatGPT works through the **OpenAI Codex** sign-in, which is a separate connection from **OpenAI** with a key. Signing in to it can change which provider Evener picks by default.

## Choose a model

Models are written `provider/model`, such as `anthropic/claude-opus-5`.

- In a new session, pick the model in the form.
- In a running session, use the model picker in the composer.
- On the command line, pass `--model provider/model` or set `EVENER_MODEL`.
- Choose a default provider in **Settings → Providers & credentials**.

For built-in browser commands, start in a native Evener session with
an empty message box and no attachments or chips. Otherwise the
command can go through as a message. Send `/model provider/model`
using the model's full ID. During a turn Evener usually queues
the change until the turn ends. During a quota wait, switching can
wake the turn and retry on the chosen model. Check which model
actually ran. Evener can reject a switch if the new model can't
use the session history.

To see what's available on a machine, run:

```sh
evener models list
```

For a reasoning model, choose an effort level beside the model name.
You can also send `/reasoning-effort high` if the model offers `high`.
Send `/reasoning-effort` alone to follow the default. Higher effort
usually costs more.

On the command line, `--reasoning-effort` takes `minimal`, `low`,
`medium`, `high`, `xhigh`, `max`, or `none`. Evener adjusts a requested
tier to the model's range. `none` turns reasoning off only on models
and providers that support it. Otherwise the provider chooses.

**Model fallbacks**, in the launch settings, lists other models to try when yours fails for good, for example on a denied or missing model or an exhausted quota. Ordinary rate limits don't trigger it.

<a id="providerstoml"></a>

## Custom endpoints and gateways

For a proxy, company gateway or local server, choose **Custom endpoint** in the connect dialog, or ask Evener:

> Add our gateway at https://gateway.example.com/v1 as a provider called work. It speaks the OpenAI API, and its key is in WORK_API_KEY.

Enter keys yourself, in Settings or your secret manager. Don't paste them into a chat.

A gateway at a different address doesn't receive your OpenAI or Anthropic key automatically. Give it its own. Check where requests and credentials will go before you use it:

```sh
evener models inspect work/your-model
```

Evener follows a redirect from your gateway, including one from http to https. It never follows a redirect from https to plain http. If a request fails that way, correct the base URL.

For local models, see [Using Evener with Ollama](ollama.md).

<a id="credential-resolution-order"></a>

If a connection uses a different key from the one you expected, run `evener providers list`. It shows where each credential comes from and which environment variable is being ignored.

<a id="cloud-transports-azure-bedrock-vertex"></a>

## Cloud providers

- **Azure** needs `AZURE_RESOURCE_NAME` and a key. You address models by your deployment names, and each deployment usually needs its own entry.
- **Vertex** needs `GOOGLE_VERTEX_PROJECT`, `GOOGLE_VERTEX_LOCATION` and Google credentials. Gemini on Vertex works only in `global`, `us` or `eu`. `global` doesn't guarantee where your data stays.
- **Bedrock** needs `AWS_REGION` and `AWS_BEARER_TOKEN_BEDROCK`. A model appearing in the list doesn't prove your account can use it.

## Rate limits and usage limits

**Rate limits:** Evener waits and retries, for up to 30 minutes per request, or within `--timeout` if you set one.

**Usage limits** (your plan or quota is used up):

- If the provider says when the limit resets, a session in the hub waits until then and carries on. **Stop** cancels the wait. Switching models retries right away on the new one. Sending a message tries once more.
- If it gives no reset time, the turn fails.
- A one-shot `evener` run never waits. It fails.

## Costs

Your provider bills you, and Evener has no spending limit. Set one with the provider.

Session details show token counts and, when the model has a published price, a **Cost** figure marked `~`. It's an estimate from list prices, not your bill. GitHub Copilot models show no cost, though they still count against your plan.

Evener also makes side calls, such as naming sessions, usually with a cheaper model from the same provider. Delegates are billed too.

<a id="image-recovery"></a>

## Images and PDFs

If the session's model can't read an image a tool returns, Evener can ask a model to describe it. Pick that model with `--vision-model`, or turn this off with `--vision-model off`. PDFs are rendered by the provider, so some providers and gateways can't read them.

If a provider rejects a JPEG's color format, Evener retries with a converted copy and warns you if colors may be off. Your original is unchanged.

If a model refuses images altogether, Evener won't silently drop one you just sent. Switch to a model that reads images.

<a id="responses-function-call-identity"></a>
<a id="reasoning-and-thinking-dialects"></a>

## When a model call fails

The error includes the provider's own message, often with a hint. `evener providers list --check` tests whether each provider answers its model list. That doesn't prove generation or quota.

Ask Evener to fix a setting, or see [Troubleshooting](troubleshooting.md). Exact formats are in the [provider reference](../internal/bundled/skills/operating-evener/references/providers.md), [`providers.toml` reference](../internal/bundled/skills/operating-evener/references/provider-config.md) and [cloud provider reference](../internal/bundled/skills/operating-evener/references/cloud-providers.md).
