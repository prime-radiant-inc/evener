# Use a local model with Ollama

Run Evener on open models served by [Ollama](https://ollama.com/), on your own machine or one you can reach. You don't need an account or API key.

Ollama has to be reachable from the machine that runs the session. If that's a remote host, `localhost` means that host, not your laptop.

## Run your first task

1. [Install Ollama](https://ollama.com/download).
2. Start it. The macOS app does this for you; on Linux, run `ollama serve`.
3. Pull a model that supports tool calling. Evener can't work without it.

   ```sh
   ollama pull llama3.1:8b
   ```

4. On the machine that runs Evener, confirm the model is listed:

   ```sh
   curl -fsS http://localhost:11434/v1/models
   ```

5. In a project with a README, run a read-only task:

   ```sh
   evener --sandbox read-only --model ollama/llama3.1:8b "summarize the README"
   ```

You should see the model read the file and summarize it. Check the summary against the file: a model being listed doesn't mean it can finish a coding task. If the sandbox won't start on Linux, see [set up bubblewrap](sandboxing.md#set-up-bubblewrap-on-linux).

<a id="context-length"></a>

## Set the context length

Do this before a long task. Evener often can't tell how much context your server allows, so it assumes a size and warns you once. If the real window is smaller, you'll hit context-limit errors.

Tell Evener the window your server is configured for, in `~/.config/evener/providers.toml`:

```toml
[providers.ollama.models."llama3.1*"]
context_window = 8192
```

This changes what Evener plans for. It doesn't change Ollama's `num_ctx`.

## Make Ollama your default

Ollama has no default model of its own, so set one. Merge this into `providers.toml`, using a model you've pulled:

```toml
default = "ollama"

[providers.ollama]
default_model = "llama3.1:8b"
```

<a id="environment-variables"></a>

## Use another machine

Set `OLLAMA_HOST`. Prompts, file contents and tool results then cross the network, so use a trusted private network or an encrypted, authenticated proxy. Never expose an unauthenticated Ollama server to the internet.

```sh
OLLAMA_HOST=192.168.1.5:11434 \
  evener --model ollama/llama3.1:8b "summarize the README"
```

For a proxy that needs a token, or Ollama Cloud, also set `OLLAMA_API_KEY`. `OLLAMA_BASE_URL` takes a full URL ending in `/v1` and wins over `OLLAMA_HOST`.

## Troubleshooting

- **`connection refused`:** Ollama isn't running, or is on another host or port. Try `curl http://localhost:11434/api/tags`.
- **`model 'X' not found`:** run `ollama pull X`.
- **Plain text instead of tool calls:** the model isn't using the tools. Try one suited to tool use.
- **Long conversations fail or get cut off:** [set the context length](#context-length).
- **Slow replies:** try a smaller or quantized model (such as `:q4_K_M`), or a machine with a GPU.

For URL forms and other details, see the [Ollama reference](../internal/bundled/skills/operating-evener/references/ollama.md).
