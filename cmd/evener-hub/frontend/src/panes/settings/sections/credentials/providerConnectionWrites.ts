import type { InstanceCreateParams, InstanceEditParams, InstanceEntry } from "@evener/appwire-client";
import type { EditSupersededReconcile } from "@evener/appwire-client/state/credentials";
import { credentialsStore } from "../../../../stores/credentials";
import { destination, type EditConfirmation, findSetup, listedInstance, listingRow } from "./providerConnectionModel";
import { appliedSelfRead } from "./reconcileListing";

/** confirmWrite runs one instance write and resolves the row it authored from
 * a listing that reflects it. The store's applied answer is authoritative. An
 * answer a newer request superseded still carries the write's own row, read
 * under the hub's write lock, but only an applied read may make that row the
 * card's baseline; without one the caller keeps its draft and says so. */
export async function confirmWrite(
  write: (reconcile: EditSupersededReconcile) => Promise<boolean>,
  targetName: string,
  includeImplicit = false,
): Promise<EditConfirmation> {
  let superseded: InstanceEntry | undefined;
  const applied = await write({
    onSuperseded: (response) => {
      // An edit can land on a curated implicit row; a create authors a new
      // explicit instance, so its row lookup keeps the implicit filter.
      superseded = includeImplicit
        ? response.instances.find((candidate) => candidate.name === targetName)
        : listingRow(response.instances, targetName);
    },
  });
  const authored = applied ? findSetup(targetName) : superseded;
  if (!authored) return { kind: "unconfirmed" };
  const read = await appliedSelfRead();
  if (!applied && !read) return { kind: "unconfirmed" };
  const found = findSetup(targetName);
  if (!found) return { kind: "unconfirmed" };
  return destination(found) === destination(authored) ? { kind: "confirmed", row: found } : { kind: "moved" };
}

export function confirmEdit(editParams: InstanceEditParams): Promise<EditConfirmation> {
  return confirmWrite((reconcile) => credentialsStore.getState().edit(editParams, reconcile), editParams.name, true);
}

export function confirmCreate(createParams: InstanceCreateParams): Promise<EditConfirmation> {
  return confirmWrite((reconcile) => credentialsStore.getState().create(createParams, reconcile), createParams.name);
}

/** writeFor picks the write a save against name needs: an edit when the hub
 * lists the name as an instance, a create when the row is only a
 * discovery-only setup. */
export function writeFor(
  targetName: string,
  editParams: InstanceEditParams,
  createParams: InstanceCreateParams,
): () => Promise<EditConfirmation> {
  return listedInstance(targetName) ? () => confirmEdit(editParams) : () => confirmCreate(createParams);
}

export async function nameIsFree(candidate: string): Promise<boolean> {
  const taken = (state: { instances: InstanceEntry[] }) =>
    state.instances.some((instance) => instance.name === candidate);
  if (taken(credentialsStore.getState())) return false;
  try {
    await credentialsStore.getState().fetchSelf();
  } catch {
    return true; // the create itself is the authority; a failed read is not a refusal
  }
  return !taken(credentialsStore.getState());
}
