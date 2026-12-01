# Session summary implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Explain progress, Git location, and time at a glance at the existing hover and sidebar widths.

**Architecture:** Share presentational groups between `SessionContextCard` and `DetailsPanelBody`. Feed them navigation summary data in the hover and the existing session activity scope in Overview. Keep fetch and copy behavior owned by their respective surfaces.

**Tech Stack:** React, TypeScript, CSS Modules, Vitest, Chrome shellguard.

**Spec:** [Progress-first summary](../specs/2026-12-01-session-summary-design.md)

## Global constraints

Use existing widgets and design tokens; no new dependency or width increase. Do not reload a transcript to populate a summary. Keep the branch when the repo is unknown. Raw remote URLs, credentials and project labels are not repository display names.

## Review focus

- A failed-only tally produces one neutral done count; missing counts stay absent.
- A failed tool remains diagnostic data without introducing an empty Usage group.
- Work time can tick during an active turn and is absent when unmeasured.
- A local repo lookup, a source-backed session, or an offline session never borrow another session's identity.
- Real text and long branch names fit the actual panels; short hover cards remain inside their viewports.

### Progress, usage and timing

Files: `panes/session/chrome/{SessionAboutParts,DetailsPanel}.tsx`, their styles and tests, `shell/rail/RailRow.tsx`, `shell/activitybar/AboutTab.tsx` and their tests (paths relative to frontend `src`).

- [x] In existing surface tests assert terminal tally = 116 for 5 running, 3 failed, 113 done; check task placement and activity before usage. Exercise both known and absent counts.
- [x] In populated and sparse cases assert Started, Updated and Work time share one section, distinct from usage, and a nonzero failed-tool count renders no metric. Run targeted Vitest and confirm intended failures.
- [x] Render shared progress and timing groups. Read `activeSubagents` and `delegatesTotal` from the selected About scope and `subagents` from the hover's own navigation row. Preserve existing zero, ended, partial and live accounting cases. Run the same suites green.

### Repository identity

Files: the shared client thread model/hydrator, `shell/gitLocation.ts`, both summary callers and their existing Git tests.

- [x] Exercise sanitized owner/repo paired with a known branch, unknown origin with branch retained, and no cross-host lookup. Observe missing rows on the original UI.
- [x] Carry the Git identity from the session or an eligible local lookup through both views, using the existing remote parser. Render the same bounded, adjacent Repo/Branch rows. Run targeted Git, hydration and both surface suites green.

### Real layout and documentation

- [x] Extend the existing browser guard using rendered DOM rectangles: one-line subagent label/value, unchanged exterior width, and a visible Git pair without overflow in both surfaces. Observe red on base and green after the changes.
- [x] Update `docs/product/session-activity.md` and the owning design contract. Run the targeted suites, typecheck, format/lint and the browser proof. Review the staged diff before committing; leave full integration gates to CI.
