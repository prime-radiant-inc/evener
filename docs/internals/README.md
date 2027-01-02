# Evener internals

These files are for whoever is changing Evener's code, person or agent. They hold exact contracts, invariants and design reasons, and they aren't published on evener.org.

Every page at the top of `docs/` is published and written for people using Evener, running a hub or building on it. Exact detail that an agent needs while it's using Evener goes in a [bundled skill](../../internal/bundled/skills/) reference.

For a plugin authoring example, see [Share a plugin through a marketplace](../plugins.md#share-a-plugin-through-a-marketplace). For parsing, persistence, and compatibility, see [Plugin catalogs and installations](plugin-catalog-format.md).

Start with [architecture](architecture.md), or find the owner of a behavior in [the subsystem map](../product/subsystems.md).

- **Agent runtime:** [job control](job-control.md), [result tools](result-tools.md), [delegates](subagent-runtime-contracts.md), [sandbox](sandbox-internals.md), [session naming](session-auto-naming.md)
- **Files on disk:** what a [session](session-files.md) and the [hub](hub-files.md) read and write
- **Models:** [providers, credentials and launch](llm-provider-config-and-launch.md), [OpenAI spend diagnostics](openai-spend-diagnostics.md)
- [ACP tool calls](acp-tools.md) covers external harnesses, shared state, and memory audit records.
- [Hub relay routing and recovery](hub-relay.md) covers shared connections, event delivery, and stalled reads.
- **Hub:** [operations](evener-hub-operations.md), [endpoints](evener-hub-endpoints.md), [state](evener-hub-state.md), [web routing](evener-hub-web-routing.md), [idle retirement](daemon-idle-retirement.md), [thread clear replacement](daemon-thread-clear-replacement.md), [Managers](managers.md), [device pairing](device-pairing.md)
- **Extensions:** [plugins and marketplaces](plugins.md), [skills](skills.md), [hooks](hooks.md), [MCP](mcp.md)
- **Measurement and audits:** [Terminal-Bench](terminal-bench.md), [simplification audit](simplification-audit.md)
- [Plugin storage and session recovery](plugin-store.md) covers revision retention, migrations, and Doctor.
