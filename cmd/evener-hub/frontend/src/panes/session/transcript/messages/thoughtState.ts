// The reasoning item's live-state rule, shared by its renderer (ThinkBlock)
// and the row planner so both agree on which thought is still current.

import type { ItemModel } from "@evener/appwire-client";

/** Whether a reasoning item is still its turn's CURRENT activity: the tail of
 * the turn's items. The wire never emits item/completed for a reasoning item
 * (only turn/completed settles it), so tail position stands in for the
 * completion the wire withholds. An item absent from the turn's items falls
 * back to current: a renderer exercised outside TurnBlock keeps wire status as
 * its only signal, and the fallback fails toward showing more, never less. */
export function isCurrentThought(item: ItemModel, turnItems: readonly ItemModel[]): boolean {
  if (turnItems.length === 0 || turnItems[turnItems.length - 1]?.id === item.id) return true;
  return !turnItems.some((candidate) => candidate.id === item.id);
}
