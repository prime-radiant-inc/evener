# Ollama reference

Configuring Evener against an Ollama server. [Use a local model with Ollama](https://evener.org/docs/ollama.html) is the guide for people.

Pointing Evener at a server elsewhere sends prompts and tool results over the network. Which server to use, and exposing one, are the user's decisions.

## Models

Use the full `ollama/<model>` name. The model needs tool calling; check its Ollama metadata. Ollama has no built-in default model: `default = "ollama"` alone picks nothing, and it needs `default_model` under `[providers.ollama]` in `~/.config/evener/providers.toml`. Without a `default` line, another provider with a default model and credentials can be chosen automatically.

```toml
default = "ollama"

[providers.ollama]
default_model = "llama3.1:8b"
```

## Context window

When the server's listing gives no window, Evener budgets against an assumed one, says so once, and compacts when measured input gets too large. `evener models inspect ollama/<model>` reports the window as unverified. Declare the server's configured value:

```toml
[providers.ollama.models."llama3.1*"]
context_window = 8192
```

This changes Evener's budget, not Ollama's `num_ctx`. A server window smaller than the budget causes context-limit errors.

## Environment variables

| Variable | Purpose | Default |
| --- | --- | --- |
| `OLLAMA_BASE_URL` | full URL including `/v1` | `http://localhost:11434/v1` |
| `OLLAMA_HOST` | `host`, `host:port` or full URL; used when `OLLAMA_BASE_URL` is unset | unset |
| `OLLAMA_API_KEY` | token for an authenticated proxy or Ollama Cloud | unset |

`OLLAMA_BASE_URL` wins and is used as written, minus a trailing slash. `OLLAMA_HOST` is expanded:

| `OLLAMA_HOST` | Becomes |
| --- | --- |
| `ollama.local` | `http://ollama.local:11434/v1` |
| `192.168.1.5:11434` | `http://192.168.1.5:11434/v1` |
| `::1` | `http://[::1]:11434/v1` |
| `https://ollama.example.com` | `https://ollama.example.com/v1` |
| `https://proxy/ollama/v1` | unchanged |
| `ollama.com` | `https://ollama.com:443/v1` |

URLs with `user:pass@`, a query, a fragment, a scheme other than `http` or `https`, or an invalid port are rejected. Proxy tokens go in `OLLAMA_API_KEY`.

## Single model calls

`llmcall` is a separate program for one model call with no agent loop. Building it: https://evener.org/docs/environment-variables.html

```sh
llmcall --provider ollama --model llama3.1:8b "Write a haiku about goroutines."
```

## Checks

- `curl -fsS http://localhost:11434/v1/models` lists models as Evener sees them.
- `ollama pull <model>` fixes `model not found`.
