# ACP session bridge implementation plan

> **For agentic workers:** Use superpowers:subagent-driven-development or superpowers:executing-plans. Check each item against running code.

**Goal:** Open and control a real foreign conversation as an Evener thread, with the five initial launch profiles and no native LLM in its path.

**Architecture:** Keep the existing detached launch, rendezvous, authenticated AppWire endpoint and history machinery. Select the foreign worker before native provider resolution. An operator-owned profile starts a supervised ACP process. Disk admission, observation, live control and vendor state have separate authorities.

**Tech stack:** Go, stable ACP v1 over stdio, existing Go AppWire, TypeScript clients.

**Spec:** [Approved design and alternatives](../specs/2026-12-01-acp-session-bridge-design.md).

## Global constraints

Linux and macOS. No implicit installs, vendor logins or network-dependent default tests. No bare shell command in a request. Stable profile identity is independent of host and model. No new UI widget without approval. Test the ACP process boundary, not mocked Evener state. Implement each step red, green, review and commit; keep unrelated work out.

## Review focus

1. Deliver a mutation twice after losing the AppWire reply: accept once, never run the child twice.
2. Lose the hub during a pending permission: reconnect to the same owner; only one valid answer wins.
3. Kill the child after a tool action: show the last observed transcript without inventing completion or resending.
4. Resolve a profile on the wrong host or under a checkout-controlled PATH: refuse or use the owning operator's configuration, never a substitute command.
5. A vendor offers richer permissions, tools or content than the bridge supports: preserve meaningful observed output and refuse unsupported actions rather than translating them into something else.

## Working increments and proof

- [ ] **Agent and launch contracts.** `internal/acpclient` owns the typed bidirectional session and process lifetime; `internal/acpprofile` owns operator-approved, fixed argv and environment. Test real pipe initialize/new/prompt/update/permission/cancel; context cancellation and process exit must release waiters. Test all five launch recipes plus a custom absolute executable and prove a missing one cannot become a native session. No discovery-time execution. `go test ./internal/acpclient ./internal/acpprofile`.
- [ ] **One real detached thread.** `cmd/evener/serve.go` branches to the ACP worker before provider resolution; `server` reuses its checked endpoint, identity, notifier and transcript publications. `cmd/evener-hub/app_models.go`, `app_threadlifecycle.go`, `spawn.go` and `internal/appsource/remote_hub_mutations.go` carry the profile separately from the host to the owning daemon. Prove the controller and owner select the same ID and a hub start sends a single message, returns streamed output, and reopens the thread. Native sentinel: existing `thread/start` routing and daemon history tests.
- [ ] **Recovery and permission.** `internal/acpbridge` owns the vendor-session binding and durable local mutation receipts. Persist dispatch intent before sending. Build user, assistant and tool items with the existing transcript writer; publish after disk admission. Exercise hub reconnect, a repeated send, a crash at dispatch, stale/competing answers and cancel. Read stored history without launching the vendor on a read. Prove each capability against its RPC, including direct calls, and never assume a vendor can reload context.
- [ ] **Clients and harness qualification.** Use existing host-scoped harness discovery and capability-based composer; cover native phone creation if the host-only picker drops a profile. Update product guidance and subsystem map. For each profile, contrast binary discovery, measured initialize, authenticated turn and tested cold restoration. Ship opt-in conformance probes for real installed profiles in addition to deterministic wire fixtures.
- [ ] **Release gate.** Run changed-package and client tests, `make lint` before push, then project CI. One finished-branch review. Report results separately for launch, prompt, approval, restart and vendor-specific qualification. Do not call a handshake a passing end-to-end turn.
