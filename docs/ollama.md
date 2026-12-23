# Using Evener with Ollama

Run Evener against open-weight models served by [Ollama](https://ollama.com/), on your own machine or one you can reach. No hosted provider account or API key is needed.

Run Ollama on the Evener host or somewhere that host can reach. A browser on your laptop does not make `localhost` mean your laptop in a remote session.

## Quick start

1. [Install Ollama](https://ollama.com/download).
2. Start the server. The macOS app does this for you; on Linux, run `ollama serve`.
3. Pull a model that supports tool calling. Evener needs it for every step.

   ```sh
   ollama pull llama3.1:8b
   ```

4. From the Evener host, confirm the model is listed:

   ```sh
   curl -fsS http://localhost:11434/v1/models
   ```

5. In a project directory with a README, run a read-only task:

   ```sh
   evener --sandbox read-only --model ollama/llama3.1:8b "summarize the README"
   ```

You should see the model read the file and summarize it. Check the answer against the file. Before a long task, [set the context window](#context-length).

### Make Ollama your default

Ollama has no built-in default model, so use the full `ollama/<model>` name. To set a default, merge this into `~/.config/evener/providers.toml`, using a model you have pulled:

```toml
default = "ollama"

[providers.ollama]
default_model = "llama3.1:8b"
```

`default = "ollama"` alone does not pick a model. Without a `default` line, another provider with a default model and credentials can be chosen automatically.

## Use a different host

Set `OLLAMA_HOST` for a server elsewhere on your network. This sends prompts and tool results over the network, so use a trusted private network or an authenticated, encrypted proxy. Do not expose an unauthenticated Ollama server publicly.

```sh
OLLAMA_HOST=192.168.1.5:11434 \
  evener --sandbox workspace-write --model ollama/llama3.1:8b "fix the failing test"
```

Behind an authenticated proxy, pass the token in `OLLAMA_API_KEY`:

```sh
OLLAMA_BASE_URL=https://ollama.example.com/v1 \
OLLAMA_API_KEY="$MY_PROXY_TOKEN" \
  evener --model ollama/llama3.1:70b "task"
```

## Choosing a model

Models without tool calling can't make progress. Check tool support in the model's Ollama metadata. Tags, templates, quantization and hardware all change results, and a model appearing in the list does not prove it can finish a coding task. Start with a read-only task and watch its tool calls.

## Context length

Evener often can't tell how large a context window your Ollama server allows. When a model's listing doesn't say, Evener budgets against an assumed window, tells you once, and compacts history when measured input gets too large. `evener models inspect ollama/<model>` reports such a window as unverified.

Set the window your server is configured for in `providers.toml`. This example declares 8192 tokens:

```toml
[providers.ollama.models."llama3.1*"]
context_window = 8192
```

This changes Evener's budget, not Ollama's `num_ctx`. If the server's window is smaller than Evener's budget, compaction can start too late and you'll hit context-limit errors. If you relied on the older built-in defaults, see [upgrading from the old schema](internals/llm-provider-config-and-launch.md#upgrading-from-the-old-schema).

## Environment variables

| Variable | Purpose | Default |
|---|---|---|
| `OLLAMA_BASE_URL` | Full URL including `/v1` | `http://localhost:11434/v1` |
| `OLLAMA_HOST` | Ollama's own variable (`host`, `host:port` or full URL); used when `OLLAMA_BASE_URL` is unset | unset |
| `OLLAMA_API_KEY` | Token for authenticated proxies or Ollama Cloud | unset |

`OLLAMA_BASE_URL` wins and is used as written, minus a trailing slash. Otherwise `OLLAMA_HOST` is expanded:

| `OLLAMA_HOST` | Becomes |
|---|---|
| `ollama.local` | `http://ollama.local:11434/v1` |
| `192.168.1.5:11434` | `http://192.168.1.5:11434/v1` |
| `::1` | `http://[::1]:11434/v1` |
| `https://ollama.example.com` | `https://ollama.example.com/v1` |
| `https://proxy/ollama/v1` | unchanged |
| `ollama.com` (Ollama Cloud) | `https://ollama.com:443/v1` |

URLs with `user:pass@`, query strings, fragments, a scheme other than `http` or `https`, or an invalid port are rejected. Put proxy tokens in `OLLAMA_API_KEY`.

## Single calls with llmcall

`llmcall` is a separate program for one model call, with no agent loop. See [how to build it](environment-variables.md#public-settings).

```sh
llmcall --provider ollama --model llama3.1:8b "Write a haiku about goroutines."
```

## Troubleshooting

**`connection refused`:** Ollama isn't running, or it listens on a different host or port. Check with `curl http://localhost:11434/api/tags`.

**`model 'X' not found`:** run `ollama pull X`.

**Plain text instead of tool calls:** the model isn't following the tool definitions. Check its template and tool support, then try a model suited to tool use.

**Long conversations get cut off:** the model's `num_ctx` is smaller than Evener's budget. [Set the context window](#context-length).

**Slow responses:** local inference is limited by your hardware. Try a quantized model (such as `:q4_K_M`), a smaller one, or a GPU machine via `OLLAMA_HOST`.

## See also

- [Provider and model reference](llm-providers.md)
- [Credentials and provider launch behavior](internals/llm-provider-config-and-launch.md)
- [Environment variables](environment-variables.md)
