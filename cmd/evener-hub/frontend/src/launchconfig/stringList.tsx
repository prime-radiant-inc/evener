// The string-list collection ceremony both launch surfaces share (the
// launchShared section's pathList/modelList fields and the spawn pane's
// advanced panel): one CollectionEditor over plain strings whose adds go
// through the caller's validate decision (dedupe, then server-side
// validation where the wire field has an RPC) and a successful add
// supersedes an explicit-empty declaration. The row shell around it - the
// label row, section styling, the explicit-empty switch - stays with each
// surface, so a surface keeps its own copy conventions.

import type { LaunchOption } from "@evener/appwire-client";
import type { ReactNode } from "react";
import { type CollectionAddResult, CollectionEditor } from "../widgets";

export interface StringListEditorProps {
  option: LaunchOption;
  items: string[];
  onChange: (items: string[]) => void;
  /** The add field's placeholder; omitted, CollectionEditor's own default. */
  addPlaceholder?: string;
  emptyMessage: string;
  /** Decides whether an add is accepted - dedupe, then any server-side
   * validation the wire field has (validatePathListAdd for a path list) -
   * returning the server-canonicalized value when one comes back. */
  validateAdd: (trimmed: string) => Promise<{ ok: true; value: string } | { ok: false; error: string }>;
  /** An explicit-empty declaration a successful add supersedes (the
   * settings-side modelList's "No model fallbacks" switch). */
  explicitEmpty?: { checked: boolean; onChange: (checked: boolean) => void };
  /** Replaces CollectionEditor's plain-text add field (a path list browses, a
   * model list picks from the catalog). */
  renderAddField?: (props: { value: string; onChange: (value: string) => void; disabled: boolean }) => ReactNode;
  /** Inherited entries shown as grayed ghost rows; [] when none. */
  inheritedItems?: readonly string[];
}

export function StringListEditor({
  option,
  items,
  onChange,
  addPlaceholder,
  emptyMessage,
  validateAdd,
  explicitEmpty,
  renderAddField,
  inheritedItems = [],
}: StringListEditorProps) {
  async function handleAdd(trimmed: string): Promise<CollectionAddResult> {
    const outcome = await validateAdd(trimmed);
    if (!outcome.ok) return { ok: false, error: outcome.error };
    onChange([...items, outcome.value]);
    if (explicitEmpty?.checked) explicitEmpty.onChange(false);
    return { ok: true };
  }

  return (
    <CollectionEditor<string>
      label={option.label}
      items={items}
      inheritedItems={inheritedItems}
      getKey={(item) => item}
      renderItem={(item) => item}
      removeLabel={(item) => `Remove ${item}`}
      onRemove={(item) => onChange(items.filter((i) => i !== item))}
      emptyMessage={emptyMessage}
      addPlaceholder={addPlaceholder}
      onAdd={handleAdd}
      renderAddField={renderAddField}
    />
  );
}
