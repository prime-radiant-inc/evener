# Host ACP harnesses as Evener sessions

The [accepted decision paper](https://artifacts.trout-rigel.ts.net/p/evener-acp-harness-designs/) compares five ways to host an agent. This implementation uses one detached Evener worker per foreign thread on the machine that owns its workspace. The user chooses a host and a harness separately. AppWire connects Evener's clients, hubs and worker. The worker is the ACP v1 client; the vendor's executable is the agent. No Evener LLM, native agent loop or proxy provider runs a foreign turn.

```mermaid
flowchart LR
  C[Web or phone] -->|AppWire| H[Owning hub]
  H -->|AppWire| B[Detached Evener worker]
  B <-->|ACP v1 over stdio| P[Operator-installed harness]
  B --> J[(Observed history and send receipts)]
```

## Contracts

* OpenCode (`opencode acp`), Pi (`pi-acp`), Google Antigravity (`agy acp`), Claude (`claude-agent-acp`) and Codex (`codex-acp`) are the first launch recipes. The last two are ACP adapters for their vendor's harness; Pi's adapter uses Pi RPC. Software installation and vendor login are explicit operator actions. The host accepts a registered profile ID, not a command line from a client or workspace. Other compatible agents can use an operator-defined profile.
* Native sessions keep their existing launch, history, permissions, execution and restore contracts. Capability discovery describes what a particular owner really offers; an unsupported procedure also refuses a direct RPC. No silent Evener, model, host or harness substitution.
* A foreign owner keeps running through a hub restart. The operator chooses what workspace, OS isolation and credentials the child can access. The worker must not pass hub credentials to the child. Do not publish a sandbox guarantee unless it applies to the entire vendor process tree. No auto-install, ambient provider probing, browser login or model request during discovery.
* The owner durably admits a send before dispatch and reuses its receipt on redelivery. A crash at the dispatch boundary is uncertain; never automatically repeat an external prompt. Saved text and tool activity are a record of observations, not a vendor checkpoint. Restore model context only when proven; otherwise serve history and offer a distinct new session.
* Handle notifications and permission requests while a prompt is outstanding. A permission reply binds to this process generation and the options the agent actually offered. Two clients cannot grant it twice. Closing the page never grants a permission; cancelling must resolve outstanding requests. Never silently map an always-grant option to a one-time user decision. Withhold unsupported input (including client FS, terminals, credentials and attachments) rather than claiming to implement it.
* Stable ACP v1 only. Receiving initialize is not evidence of a completed turn, vendor login, tool execution or restoration. Run real-harness tests explicitly; deterministic CI runs the real Evener path against a process at the ACP boundary.

## Alternatives

Calling the harness as a native tool leaves Evener as the real conversation. A hub-owned ACP connection loses a live turn when the hub restarts. A shared engine would put native execution and restore at risk before the common contract is known. Converting native Evener to ACP also solves outbound interoperability, which is outside this feature. The detached worker confines the new failure modes to foreign sessions and preserves first-class threads.
