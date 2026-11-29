// Shared building blocks for a tool descriptor's expanded body: the labeled
// block, the per-item memo, the intent-only-when-the-row-does-not-say-it rule,
// the leftover-arguments reducer and the raw-arguments fallback. The
// descriptors that render a call's own fields (compact_context,
// notes_agent_set) read the same rules from here instead of each carrying a
// copy that can drift.

import type { ReactNode } from "react";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { statedIntentOf } from "../ToolRow";
import styles from "./toolfields.module.css";

const CLASS = {
  field: requireClass(styles.field, "toolfields.module.css", "field"),
  label: requireClass(styles.label, "toolfields.module.css", "label"),
};

// One labeled block per request field. The label idiom (meta-table style:
// sentence-case caption-size sans) is shared, so adjacent bodies cannot drift
// apart in structure or a11y attributes.
export function Field({ label, section, children }: { label: string; section: string; children: ReactNode }) {
  return (
    <div className={CLASS.field} data-section={section}>
      <div className={CLASS.label}>{label}</div>
      {children}
    </div>
  );
}

// Items are immutable and a streaming delta builds a new item object, so a
// weakly-keyed memo makes hasBody - which the row calls on every render,
// collapsed or not - and the expanded body share one computation instead of
// re-parsing a multi-KB argumentsJSON each time. Entries die with their items.
export function weakMemo<Item extends object, Parts>(compute: (item: Item) => Parts): (item: Item) => Parts {
  const memo = new WeakMap<Item, Parts>();
  return (item) => {
    const cached = memo.get(item);
    if (cached !== undefined) return cached;
    const parts = compute(item);
    memo.set(item, parts);
    return parts;
  };
}

// The intent argument renders in the body only when the row is not already
// showing it (ToolRow's statedIntentOf: a blank description means no stated
// intent): an argument that differs from the stated intent, or a row with no
// stated intent at all. Never duplicated, never dropped.
export function intentTextOf(item: { description?: string }, intent: string | undefined): string | undefined {
  const trimmedIntent = intent?.trim();
  return trimmedIntent !== undefined && trimmedIntent !== "" && trimmedIntent !== statedIntentOf(item)
    ? intent
    : undefined;
}

// Everything the pretty blocks did not consume: keys outside the tool's
// schema, and known keys whose values came in the wrong type. A null-prototype
// accumulator (reducer.ts's prunedForStringify idiom) keeps a key literally
// named __proto__ an own property, so it survives into the block like the
// generic dump shows it. `skip` names an absent-shaped value a tool treats as
// "not provided" (compact_context's null reload_skills).
export function leftoverArgs(
  args: Record<string, unknown>,
  consumed: ReadonlySet<string>,
  skip?: (key: string, value: unknown) => boolean,
): Record<string, unknown> {
  const leftovers: Record<string, unknown> = Object.create(null);
  for (const [key, value] of Object.entries(args)) {
    if (consumed.has(key) || skip?.(key, value)) continue;
    leftovers[key] = value;
  }
  return leftovers;
}

// parseArgs degrades malformed JSON, and well-formed JSON that is not an
// object, to an empty map. The body keeps showing the untouched text then,
// rather than hiding the call's only content.
export function rawArgsText(argumentsJSON: string | undefined, args: Record<string, unknown>): string | undefined {
  return argumentsJSON !== undefined && argumentsJSON.trim() !== "" && Object.keys(args).length === 0
    ? argumentsJSON
    : undefined;
}
