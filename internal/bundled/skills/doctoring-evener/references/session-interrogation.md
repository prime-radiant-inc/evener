# Test a hypothesis about a model response

A later response can suggest a cause for investigation. It cannot prove
what the original model saw, what a gateway forwarded, or why the model
made a choice. A model can infer a tool description from prior examples
or repeat it from the conversation. It can also give a plausible but
mistaken explanation.

## Start with saved evidence

Use `doctor_evener` to check the original transcript and recorded provider
attempts. Identify the turn, model, and tool. Distinguish an actual call
from a mention. If the API log exists, its metadata describes what Evener
observed. The report omits raw bodies. An authorized operator can check
the original private recording locally when the precise outgoing request
matters. Keep credentials, prompts, and private code out of the report.

## A separate experiment for the operator

The bundled doctor inspects saved state. It must not use its shell to run
a model. If the user authorizes a live experiment, explain the costs and
what history the provider will receive. API logging saves private request
and response bodies. A copy of the session directory alone does not
isolate the project, credentials, hooks, or external services.

1. Preserve the original. Work in a disposable project under a
   separate test account or isolated environment. Use a clean home
   and environment with only approved provider settings, credentials,
   and integrations. Check project instructions, hooks, skills, and
   plugins before starting. Review the personal `AGENTS.md` too.
   Evener loads it from the user config root before project instructions.
   Its contents can reach both the provider and the API log. Use an
   absolute, private `XDG_CONFIG_HOME` with only approved files under
   `evener/`. Check provider and credential path overrides separately.
2. Set `model` and `question`. Ask about observable options and which one
   fits a concrete task. Use a new private directory for `scratch` and
   verify sandbox support before starting. `--state-dir` moves session
   history. Native memory still uses the host's state root. Disable it
   to keep the personal memory index out of the request and API log.

   ```sh
   evener --disable-memory --state-dir "$scratch" --model "$model" \
     --sandbox read-only --sandbox-net off --api-log on --timeout 2m \
     --max-rounds 2 "$question"
   ```

3. If the experiment specifically requires the prior conversation, use a
   consistent private copy of the state directory in a separate, isolated
   environment. Identify the parent with `evener --state-dir "$copy"
   --list-sessions`. Review the conversation and saved launch prompt
   privately before authorizing a replay. A `--resume-with` child can
   reuse the original personal and project instructions even with a clean
   config directory.

   - Check `launch_system_prompt` in `sessions/<id>.meta.json` and
     `system_prompt` in the header of `sessions/<id>.transcript.jsonl`.
     A valid saved metadata prompt takes precedence. Doctor's transcript
     report omits the launch prompt.
   - Inspect the parent's saved configuration and the files it names.
     Check `mcp_inline` and `mcp_config_files` for servers that Evener
     could start or contact on restore.
   - A child can inherit a Code Mode workspace. `run_code` can read
     saved values that never appeared in the conversation.

   Stick to offline evidence unless the user approves those integrations
   and the data that might reach the provider and log. The child also
   inherits the parent's saved sandbox, network policy, and round limit.
   The flags `--sandbox`, `--sandbox-net`, and `--max-rounds` cannot
   tighten those settings.
   If you cannot safely reproduce the original permissions, stop at
   the offline evidence. Keep `--timeout` (here `2m`) and `--disable-memory`.
   Both apply to the child. Disabling memory leaves context already
   in the saved conversation intact.
4. Locate the new session. Compare the reply, transcript, and API report
   with the prediction. Context limits and compaction can change what the
   model sees. A round limit cannot cap spending or guarantee one request.

For example, if the model rarely uses file search, check which tools
Evener offered. In one fresh trial, ask the model to read a named file
and find a setting. In another, ask it to find the same setting without
naming the file. Keep the project, model, tools, and sandbox settings
the same. Compare the first tool choice. Mark any trial that hits the round
limit as incomplete. Report any explanation separately from the calls
you observed.
