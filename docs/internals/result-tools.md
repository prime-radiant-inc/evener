# Result tools

A native session registers one tool for replies. Its default name is
`communicate`. Changing the name must preserve the output contract,
the executor, and the prompt's account of available tools. An external
ACP harness in `ToolsOnly` mode supplies its own replies. Evener removes
the seeded result tool in that mode.

## Bind the profile

[CLI startup](../../cmd/evener/serve.go) builds a profile before
session registration. Keep these [overrides](../../agent/provider/profile_overrides.go)
in order.

1. `WithCommunicateOutputSchema` replaces `properties.output` on the
   profile's canonical `communicate` definition. It copies the schema
   and the parameter maps. No default output properties survive the
   replacement unless the caller supplied them. A nil or empty map
   leaves the profile alone. A nonempty schema must pass the
   [draft 2020-12 check](../../llm/tool_validation.go). A validation
   or copy error stops binding.
2. `WithAllowedDecisions` sets `output.properties.decision` to a string
   enum and adds `decision` to `output.required` if missing. Other
   properties and requirements survive. The [parser](../../cmdutil/cmdutil.go)
   trims each value and drops empty strings. If it can't decode the
   input as a JSON string array, it splits on commas. Check values at
   the source. A malformed list can become literal choices.

Decision injection needs a `properties` map inside `output`. Without
one, or if copying the parameters fails, it leaves the definition alone.
Use an object schema with that map for routing. Verify each returned choice before acting.

The outer schema requires `content`. It leaves `next` and `output`
optional so the agent can send an update or wait quietly without
inventing a result. An explicit binding makes the handler require
`output` for `send_and_end_turn`, even for a schema identical to the
default. Presence and truth are separate. A supplied `false`, `null`,
or empty object counts if the schema admits it.

## Register one name

The [profile registry](../../agent/internal/toolcatalog/registry.go) seeds
canonical definitions with `profilePlaceholderExecutor` and caches
a clone. Seeding ignores registration errors. The
[registry](../../agent/internal/tool/registry.go) compiles each
parameter schema. A reference to an external document can pass the
draft check but fail [compilation](../../llm/closed_schema.go).
Even a local reference such as `#/$defs/item` can fail. Evener nests
the schema under `properties.output`. Without a separate base URI,
the fragment looks for `$defs` at the tool schema's root. Inline the
definitions to avoid this dependency.

When seeding loses `communicate`, the final handler can fall back to
the default schema. A renamed tool can then advertise and accept
results without the caller's custom fields or decision enum. Even
the default name warrants a check. Its advertisement can still use
the profile parameters while its handler uses the fallback.

Keep [result registration](../../agent/session_tool_registry.go)
last among intrinsic tools so it can check what the session already owns.

- Validate the [name](../../llm/tool_validation.go) at registration.
  Reject collisions with registered names, their provider aliases,
  and native `web_search` where the provider owns it. Reserve `ask_user`
  even when unavailable. A session that strips memory tools also
  rejects the `memory_` prefix.
- Copy the canonical definition before changing its name. This preserves
  the profile's schema and metadata. Without a seeded definition, start
  from `DefCommunicateNamed`. Add the answer option only when the session
  can await a reply.
- Install the real handler under the effective name. Propagate registration
  errors from this step during construction. After success, remove the canonical
  entry if the name changed. Leaving it in the registry advertises an
  unwired tool. Mutating the cached copy could change another session.
- [`profileWireToolDefs`](../../agent/session_tool_definitions.go) applies
  the same rename before comparing profile and advertised tools for the
  prompt. Renaming the tool must leave `communicate` off the list of
  unavailable tools.

Check the provider request as well as the registry. When Code Mode is
off, registration can accept `run_code` as a result name. The tool
list then hides it in direct mode or gives it the JavaScript schema
in hybrid mode. Use a name outside the built-in tool set.

## Check the caller's result

The handler captures the winning call's text, normalized reply, and
structured value together. It decodes output numbers as `json.Number`.
With a binding it preserves even an empty object or an explicit
JSON null if allowed. With the unbound default schema, `output: {}`
leaves no structured value. Inspect the captured value when testing
the schema. A text comparison can miss lost fields.

The [one-shot CLI](../../cmd/evener/run.go) prints the reply after the
job drain. A nonblank `message` or `decision`, nonempty `data` object,
or nonempty `artifacts` array selects the normalized JSON envelope.
A blank message then falls back to the reply text. Other top-level
fields never enter that envelope. Without a meaningful envelope field,
the reply is text. A Stop hook can substitute its own reply.
See [structured output for scripts](../automation.md#get-structured-output).

## Switch, restore, and verify

A [model switch](../../agent/session.go) carries the canonical definition
and binding flag through `WithCommunicateOverridesFrom`. The
[configuration snapshot](../../agent/session_config.go) saves the result
tool name. A one-shot resume uses the saved name and rebuilds the
profile from this launch's schema and decisions. Supply them again.
A [restored delegate](../../agent/delegate_create.go) can rebind
its recorded result schema. Registration never rewrites earlier calls.

Use the [registration tests](../../agent/session_drain_as_steer_turn_boundary_test.go)
to check default, explicit, and renamed tools, invalid names, prompt
comparison, and dispatch. Compare executor identities to catch an
unwired tool without invoking unrelated tools. Exercise
[collisions and restore](../../agent/session_drain_as_steer_turn_boundary_test.go) and
[profile overrides](../../agent/session_drain_as_steer_turn_boundary_test.go) with the
provider boundary scripted. Check the advertised and registered shapes,
invalid decisions, missing fields, and captured value. Test CLI stdout
separately.
