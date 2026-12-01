// Shared building blocks for a tool descriptor's expanded body: the labeled
// block, the per-item memo and the raw-arguments fallback. The descriptors
// that render a call's own fields (compact_context, urls_add/urls_remove,
// notes_agent_set) read the intent and leftover-argument rules from the
// package (toolCallText.ts) instead of each carrying a copy that can drift.

import type { ReactNode } from "react";
import { requireClass } from "../../../../widgets/internal/requireClass";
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

// parseArgs degrades malformed JSON, and well-formed JSON that is not an
// object, to an empty map. The body keeps showing the untouched text then,
// rather than hiding the call's only content.
export function rawArgsText(argumentsJSON: string | undefined, args: Record<string, unknown>): string | undefined {
  return argumentsJSON !== undefined && argumentsJSON.trim() !== "" && Object.keys(args).length === 0
    ? argumentsJSON
    : undefined;
}
