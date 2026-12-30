import type { LaunchConfigLayer, LaunchFormState } from "@evener/appwire-client";
import { connectionStore } from "../../../stores/connection";

// Only the active browser client and host registration can recover these
// edits. Configuration can contain credentials, so never use web storage.
interface Drafts {
  instructions?: { path: string; text: string; baseline: string };
  defaults: Map<string, { state: LaunchFormState; current: LaunchConfigLayer; conflict: boolean }>;
}

const clients = new WeakMap<object, WeakMap<object, Drafts>>();
export function editorDrafts(owner?: object): Drafts | undefined {
  const client = connectionStore.getState().client;
  if (!client || !owner) return;
  let hosts = clients.get(client);
  if (!hosts) {
    hosts = new WeakMap();
    clients.set(client, hosts);
  }
  let drafts = hosts.get(owner);
  if (!drafts) {
    drafts = { defaults: new Map() };
    hosts.set(owner, drafts);
  }
  return drafts;
}
