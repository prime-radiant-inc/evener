# External harnesses implementation plan

> **For agentic workers:** Use superpowers:subagent-driven-development for isolated test-first slices.

**Goal:** Install and manage external agents on the host that will run them.

**Architecture:** The owning hub serves a host-admin inventory and accepts fixed actions. New Session consumes the same merged executable registry; the Settings client owns no commands or credentials.

**Tech stack:** Go, AppWire, React/TypeScript, existing Settings widgets.

**Spec:** [External harnesses](../specs/2026-12-05-acp-harness-admin-design.md).

## Global constraints

No sudo, vendor credential handling, automatic prompt, overwrite of manual configuration, remote-to-local fallback, or modification of active sessions. No public release actions.

## Review focus

Missing manual override shadowing a managed profile; companion executable absent from service PATH; disconnect after install admission; stale response after host selection changes; ACP probe succeeds after a real prompt reports auth required.

## Slices

- [ ] Registry: extend `internal/acpprofile/profile_test.go` to exercise inventory and new-session discovery from two independent roots, including missing manual overrides. Run `go test ./internal/acpprofile` red, then implement a separate atomic managed selection registry and recipe-specific child PATH. Re-run and commit.
- [ ] Recipes: in `internal/acpinstall` test pinned upstream package selection, host prerequisites, isolated user-scope install, verification and interruption before registration. Run `go test ./internal/acpinstall` red, implement and re-run; qualify actual installers outside ambient state.
- [ ] Host: connect `cmd/evener-hub/app_host_admin.go` to inventory, mutation, operation status and bounded no-prompt probe. Extend real host-request tests first; cover deduplication, remote owner, interrupted response, malformed input, absent authority and no prompt or credential leakage. Run affected Go packages under race.
- [ ] Settings: extend `cmd/evener-hub/frontend/src/panes/settings/sections.ts` and renderer. Test real widget controls, host changes, remote disconnects and typed auth outcomes. Bind the selected host to every read/action; run focused vitest, typecheck and browser checks.
- [ ] Integration: verify from two hosts through Settings and New Session. Exercise partial installation, manual override, phone layout, no-prompt checks and retained history. Update operator guide and subsystem map to describe only verified behavior; review complete local diff before handoff.
