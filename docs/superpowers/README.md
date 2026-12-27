# Superpowers working records

Specs, plans, reviews, and evidence produced while building features. These are
**process records**: they document how a change was planned and verified, not
what the product does. Treat them as history.

For current behavior use `docs/` and `docs/product/`. For the design law of the
web UI, use [`docs/web-ui/design-system.md`](../web-ui/design-system.md).

## What is here

| Path | Contents |
| --- | --- |
| `specs/` | Designs awaiting integration into the owning guides. |
| `plans/` | Implementation checklists. |
| `audits/` | Findings and verification records. |
| `iterations/` and `spikes/` | Explorations and experiments. |
| `research/` | Reading and comparison studies that informed a design. |
| `reviews/` | Independent review records. |
| `handoffs/` | Context written for a successor session or engineer. |
| `notes/` | Loose working notes. |
| `proofs/` | Captured evidence for a specific claim or gate. |
| `mockups/` | Static mockups and reference images. |

To find a retired design, use Git history. For example, run
`git log -- docs/superpowers/specs/` from the repository root.

## Status rules

- A plan is not a promise. A checked box means a step was done in that effort,
  not that the behavior still exists. The plans themselves are deleted once
  they stop holding an undelivered decision: a program plan with open
  workstreams is handed to an issue first.
- A spec marked **Proposed** describes an intention. A spec marked **Approved**
  records a decision; the code and the current guides show whether it shipped.
- Check conflicting accounts against the implementation and its tests.
- Do not rewrite an old record to match today's behavior. Write the current rule
  into its owning guide and, if the record is worth keeping, leave it as it was.

`make docs-check` checks README indexes here. It skips links in dated records,
which can point to paths and line numbers that have since changed.
