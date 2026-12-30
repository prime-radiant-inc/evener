import type { SessionActivityContext } from "@evener/appwire-client";
import { activitySidebarStore } from "../../shell/activitybar/activitySidebarStore";
import { conversationPaneLifetime, type PaneLifetime } from "../../shell/paneLifetime";
import { refParam } from "../../shell/routing";
import {
  activeAgentColumn,
  cancelPaneFocus,
  type OpenPaneRecord,
  presentedPanes,
  requestPaneFocus,
  selectAgentColumn,
  workspaceStore,
} from "../../shell/workspace";
import { connectionStore } from "../../stores/connection";
import { sessionActivitySnapshot } from "../../stores/sessionActivity";
import { retainedTranscriptReadView } from "../session/transcript/transcriptReadView";
import { focusAgentColumn } from "./agentName";
import {
  associatedCascade,
  cascadeOrigin,
  cascadeOriginRef,
  recordCascadeOrigin,
  recordCascadeReturnedOrigin,
} from "./inspectionOrigin";
import {
  type CascadePath,
  type CascadeScope,
  type DelegateEdgeIntent,
  deriveCascadePath,
  drillZoomIntent,
  popZoomIntent,
  renderedScopes,
  type SessionZoomParams,
  zoomIntentOf,
} from "./intent";
import "./index";
import "../session";
import "../transcript";

const userTransitions = new WeakSet<SessionZoomParams>();

export function hasCascadeUserTransition(params: SessionZoomParams): boolean {
  return userTransitions.has(params);
}
export function clearCascadeUserTransition(params: SessionZoomParams): void {
  userTransitions.delete(params);
}

function contextFor(ref: string): SessionActivityContext | null {
  const client = connectionStore.getState().client;
  return client ? (sessionActivitySnapshot(client, ref, "session")?.context ?? null) : null;
}
function intentFor(pane: OpenPaneRecord): SessionZoomParams | null {
  const parsed = zoomIntentOf(pane);
  // Legacy Return retains the exact source params. Inspection uses the
  // validated read-only descriptor and leaves its separate source untouched.
  if (!parsed) return null;
  if (parsed.inspection) return parsed;
  return { ...parsed, source: (pane.params as SessionZoomParams).source };
}
function pathFor(params: SessionZoomParams): CascadePath {
  return deriveCascadePath(params, contextFor(params.ref));
}

/** The recorded edge chain that pins an authoritative ancestry to the refs the
 * path should render. deriveCascadePath honours an edge alias only through the
 * child node's delegate identity, so a scope the ancestry alone supplies — one
 * no recorded edge names — is persisted by re-encoding the whole path from the
 * ancestry, not just the recorded segment. Returns null when the ancestry
 * cannot express the chain (a node with no delegate identity), so the caller
 * reports the resume unapplied instead of a false success. */
function ancestryEdges(
  context: SessionActivityContext,
  leafRef: string,
  requested: readonly string[],
): DelegateEdgeIntent[] | null {
  const nodes: { ref: string; delegateId?: string }[] = [
    ...context.ancestors,
    { ref: leafRef, delegateId: context.delegateId },
  ];
  if (nodes.length !== requested.length) return null;
  const edges: DelegateEdgeIntent[] = [];
  for (let index = 1; index < nodes.length; index += 1) {
    const delegateId = nodes[index]?.delegateId;
    const ownerRef = requested[index - 1];
    const childRef = requested[index];
    if (typeof delegateId !== "string" || delegateId.trim() === "" || ownerRef === undefined || childRef === undefined)
      return null;
    edges.push({ ownerRef, childRef, delegateId });
  }
  return edges;
}
function requestedOwner(ref: string, ownerRef: string): boolean {
  return ref === ownerRef || contextFor(ref)?.ref === ownerRef;
}
function pruneViews(lifetime: PaneLifetime, refs: ReadonlySet<string>): void {
  for (const view of [...lifetime.readViews.values()]) {
    if (refs.has(view.requestedRef)) continue;
    if (view.role === "cascade") view.dispose();
    else view.setReadable(false);
  }
  for (const ref of lifetime.resolvedSessions.keys()) {
    if (!refs.has(ref)) lifetime.resolvedSessions.delete(ref);
  }
}
function updateIntent(pane: OpenPaneRecord, params: SessionZoomParams, userTransition = false): boolean {
  if (!workspaceStore.getState().panes.includes(pane)) return false;
  const refs = new Set(pathFor(params).scopes.map((scope) => scope.requestedRef));
  pruneViews(conversationPaneLifetime(pane), refs);
  if (userTransition) userTransitions.add(params);
  const committed = workspaceStore.getState().retypePane(pane, "sessionZoom", params);
  if (committed && userTransition) activitySidebarStore.getState().selectOwner(params.ref);
  return committed;
}

/** `Array.isArray` does not narrow a `readonly` array out of a union in the
 * false branch, so the chain test is a declared predicate. */
function isDelegateChain(
  value: DelegateEdgeIntent | readonly DelegateEdgeIntent[],
): value is readonly DelegateEdgeIntent[] {
  return Array.isArray(value);
}

function edgesForChain(chain: readonly DelegateEdgeIntent[], firstOwnerRef?: string): DelegateEdgeIntent[] {
  return chain.map((step, index) => ({
    ownerRef: index === 0 && firstOwnerRef !== undefined ? firstOwnerRef : step.ownerRef,
    childRef: step.childRef,
    delegateId: step.delegateId,
  }));
}

function deepestRenderedScope(
  scopes: readonly CascadeScope[],
  chain: readonly DelegateEdgeIntent[],
): { index: number; owner: CascadeScope } | undefined {
  for (let index = chain.length - 1; index >= 0; index -= 1) {
    const step = chain[index];
    if (!step) continue;
    const owner = scopes.find((scope) => requestedOwner(scope.requestedRef, step.ownerRef));
    if (owner) return { index, owner };
  }
  return undefined;
}

/** Fold the chain's hops from `start` onto `intent`. The first hop rebases
 * onto the scope the cascade already renders (an aliased requested ref), so
 * the recorded edge names the same ref the path draws. */
function drillChain(
  intent: SessionZoomParams,
  chain: readonly DelegateEdgeIntent[],
  start: number,
  firstOwnerRef: string,
): SessionZoomParams {
  let next = intent;
  for (const edge of edgesForChain(chain.slice(start), firstOwnerRef)) {
    next = drillZoomIntent(next, edge);
  }
  return next;
}

// Tool rows carry a delegate identity even when the Agents tree isn't
// mounted. Resolve their immediate owner against the visible drill path,
// never against a similarly named session or unrelated inspector.
export function enterAgentLink(ref: string, parentRef: string, delegateId?: string): boolean {
  const state = workspaceStore.getState();
  const visible = presentedPanes(state.panes);
  const panes = [...visible].sort(
    (a, b) => Number(b.id === state.focusedPaneId) - Number(a.id === state.focusedPaneId),
  );
  for (const pane of panes) {
    const intent = intentFor(pane);
    if (!intent) continue;
    const scopes = renderedScopes(pathFor(intent).scopes, cascadeOriginRef(pane));
    const existing = scopes.find((scope) => requestedOwner(scope.requestedRef, ref));
    if (existing) {
      focusAgentColumn(pane.id, existing.requestedRef);
      return true;
    }
  }
  const owner = panes.find((pane) => {
    const intent = intentFor(pane);
    if (intent) return pathFor(intent).scopes.some((scope) => requestedOwner(scope.requestedRef, parentRef));
    const session = pane.type === "session" ? refParam(pane.params) : null;
    return session && requestedOwner(session, parentRef);
  });
  if (!owner || !ref.trim() || parentRef === ref) return false;
  const client = connectionStore.getState().client;
  const root = contextFor(parentRef)?.rootRef;
  let id = delegateId?.trim();
  if (!id && client) {
    for (const scope of new Set([parentRef, root])) {
      if (!scope) continue;
      id = sessionActivitySnapshot(client, scope, "subtree")?.delegates?.rows.find(
        (row) => row.childRef === ref && requestedOwner(parentRef, row.ownerRef),
      )?.delegateId;
      if (id) break;
    }
  }
  if (!id) return false;
  enterAgentCascade({ ownerRef: parentRef, childRef: ref, delegateId: id }, owner.id, parentRef);
  return true;
}

/** Enter a delegate's cascade, or a nested delegate's whole parent-to-child
 * chain: a caller that knows the nesting passes every hop, so a depth-2 child
 * opens the full path (root -> parent -> child) with its origin pane still
 * recorded. */
export function enterAgentCascade(
  targetOrChain: DelegateEdgeIntent | readonly DelegateEdgeIntent[],
  sourcePaneId?: string,
  scopeRef?: string,
): string {
  const chain: readonly DelegateEdgeIntent[] = isDelegateChain(targetOrChain) ? targetOrChain : [targetOrChain];
  const first = chain[0];
  const target = chain[chain.length - 1];
  if (first === undefined || target === undefined) {
    throw new Error("enterAgentCascade requires at least one delegate");
  }
  const workspace = workspaceStore.getState();
  const source = presentedPanes(workspace.panes).find((pane) => pane.id === (sourcePaneId ?? workspace.focusedPaneId));
  if (source) {
    const intent = intentFor(source);
    if (intent) {
      // Deepest first: a chain whose parent is already a rendered scope drills
      // from the parent straight to the child, while one anchored at the root
      // rebuilds every hop from it.
      const scopes = pathFor(intent).scopes;
      // Reading an existing ancestor isn't a branch change. Keep the
      // descendant path, retained transcripts and scroll positions intact.
      const hit = renderedScopes(scopes, cascadeOriginRef(source)).find((scope) =>
        requestedOwner(scope.requestedRef, target.childRef),
      );
      if (hit) {
        focusAgentColumn(source.id, hit.requestedRef);
        return source.id;
      }
      const deepest = deepestRenderedScope(scopes, chain);
      if (deepest) {
        updateIntent(source, drillChain(intent, chain, deepest.index, deepest.owner.requestedRef), true);
        return source.id;
      }
      if (scopeRef !== undefined && scopes.some((scope) => requestedOwner(scope.requestedRef, scopeRef))) {
        updateIntent(source, { ...intent, ref: target.childRef, edges: edgesForChain(chain) }, true);
        return source.id;
      }
    }
    const ref = refParam(source.params);
    if (ref && source.type === "session") {
      const matchesDirectOwner = requestedOwner(ref, first.ownerRef);
      const matchesScope = scopeRef !== undefined && requestedOwner(ref, scopeRef);
      if (matchesDirectOwner || matchesScope) {
        const edges = edgesForChain(chain, matchesDirectOwner ? ref : undefined);
        const existing = associatedCascade(source);
        if (existing) {
          const existingIntent = intentFor(existing);
          if (!existingIntent) throw new Error("Associated cascade has invalid intent");
          const hit = renderedScopes(pathFor(existingIntent).scopes, cascadeOriginRef(existing)).find((scope) =>
            requestedOwner(scope.requestedRef, target.childRef),
          );
          if (hit) {
            focusAgentColumn(existing.id, hit.requestedRef);
            return existing.id;
          }
          let next: SessionZoomParams;
          if (matchesDirectOwner) {
            next = existingIntent;
            for (const edge of edges) next = drillZoomIntent(next, edge);
          } else {
            const deepest = deepestRenderedScope(pathFor(existingIntent).scopes, chain);
            next = deepest
              ? drillChain(existingIntent, chain, deepest.index, deepest.owner.requestedRef)
              : { ...existingIntent, ref: target.childRef, edges };
          }
          updateIntent(existing, next, true);
          workspaceStore.getState().focusPane(existing.id);
          return existing.id;
        }
        const params: SessionZoomParams = {
          ref: target.childRef,
          source: { type: "session", params: { ref } },
          edges,
          inspection: { origin: { paneId: source.id, type: "session", ref } },
        };
        userTransitions.add(params);
        const id = workspace.openPane("sessionZoom", params, { slot: "secondary" });
        const inspector = workspaceStore.getState().panes.find((pane) => pane.id === id);
        if (!inspector) throw new Error("Opened cascade was not committed");
        recordCascadeOrigin(inspector, source);
        activitySidebarStore.getState().selectOwner(target.childRef);
        return id;
      }
    }
  }
  const params: SessionZoomParams = {
    ref: target.childRef,
    source: { type: "session", params: { ref: first.ownerRef } },
    edges: edgesForChain(chain),
    inspection: { origin: null },
  };
  userTransitions.add(params);
  const opened = workspace.openPane("sessionZoom", params, { slot: "secondary" });
  activitySidebarStore.getState().selectOwner(target.childRef);
  return opened;
}

export function popAgentCascade(paneId: string, ref: string): void {
  const pane = workspaceStore.getState().panes.find((record) => record.id === paneId);
  if (!pane) return;
  const params = intentFor(pane);
  if (!params) return;
  // The origin conversation never renders in the pane, so no surface can pop
  // the cascade to it: selecting it would leave an empty track.
  if (cascadeOriginRef(pane) === ref) return;
  const next = popZoomIntent(params, ref, pathFor(params));
  if (next !== params) updateIntent(pane, next, true);
}
export function returnFromAgentCascade(paneId: string): void {
  const workspace = workspaceStore.getState();
  const pane = workspace.panes.find((record) => record.id === paneId);
  if (!pane) return;
  const params = intentFor(pane);
  if (!params) return;
  if (params.inspection) {
    const origin = cascadeOrigin(pane);
    const originLifetime = origin ? conversationPaneLifetime(origin) : null;
    const current = origin ? workspace.panes.find((record) => record.id === origin.id) : undefined;
    const survivingOrigin =
      current &&
      current.slot !== "parked" &&
      originLifetime?.alive &&
      conversationPaneLifetime(current) === originLifetime
        ? current
        : null;
    cancelPaneFocus(pane.id);
    // Focus the surviving origin BEFORE closePane so close-time observers
    // (attentionHistory retirement, DockHost ensureMainPane) see the returned
    // source as the live survivor rather than a null focus fallback to "/".
    if (survivingOrigin !== null) {
      recordCascadeReturnedOrigin(survivingOrigin);
      workspace.focusPane(survivingOrigin.id);
    }
    workspace.closePane(pane.id);
    if (survivingOrigin !== null && workspaceStore.getState().panes.includes(survivingOrigin)) {
      workspaceStore.getState().focusPane(survivingOrigin.id);
      requestPaneFocus(survivingOrigin.id);
    }
    return;
  }
  const lifetime = conversationPaneLifetime(pane);
  pruneViews(lifetime, new Set([lifetime.sourceRef]));
  retainedTranscriptReadView(lifetime, lifetime.sourceRef, lifetime.sourceType).setReadable(true);
  workspace.retypePane(pane, params.source.type, params.source.params);
}
/** Only a committed scope can fence identity. An abandoned result holds an old
 * record and cannot publish intent, even if its pane ID has been reused. */
export function reconcileCascadeBinding(expected: OpenPaneRecord, ref: string, sessionId: string): void {
  if (!workspaceStore.getState().panes.includes(expected)) return;
  const params = intentFor(expected);
  if (!params) return;
  const path = pathFor(params);
  const index = path.scopes.findIndex((scope) => scope.requestedRef === ref);
  if (index < 0) return;
  const lifetime = conversationPaneLifetime(expected);
  const previous = lifetime.resolvedSessions.get(ref);
  if (previous && previous !== sessionId) {
    const retired = new Set(path.scopes.slice(index).map((scope) => scope.requestedRef));
    for (const view of [...lifetime.readViews.values()]) if (retired.has(view.requestedRef)) view.dispose();
    for (const key of retired) lifetime.resolvedSessions.delete(key);
    const next = popZoomIntent(params, ref, path);
    updateIntent(expected, { ...next });
  }
  lifetime.resolvedSessions.set(ref, sessionId);
}

/** A store-driven resume returned a new ref for the conversation shown at
 * `ref` in this cascade. Replace the path entry in place — the resumed
 * conversation keeps its position and its drilled descendants, whose parent
 * edges follow the resumed identity — so the column re-renders on the
 * resumed ref with a fresh retained reader and the carried draft. The
 * resume driver has already hydrated the resumed ref before it publishes
 * the identity this answers.
 *
 * The retained lifetime is the frame's identity: a same-commit pair of
 * resumes (whichever applies first retypes the pane record the other
 * captured) still resolves the current record through it, while a wholesale
 * replacement (a closed pane, a reused pane id) cannot inherit the resume.
 * The whole rendered path is re-encoded, so a scope the authoritative
 * ancestry alone supplies — one no recorded edge names, as after popping
 * above the recorded segment — is pinned to the resumed ref too, and the
 * change is reported applied only once the derived path follows it.
 * Returns whether the frame applied the change, so the caller acknowledges
 * the resume only then. A resumed source conversation also moves the source
 * descriptor and the lifetime's retained source ownership, so Return
 * reopens the resumed identity instead of the superseded one. */
export function resumeCascadeScope(lifetime: PaneLifetime, ref: string, resumedRef: string): boolean {
  if (ref === resumedRef) return true;
  if (!lifetime.alive) return false;
  const current = workspaceStore.getState().panes.find((record) => record.id === lifetime.paneId);
  if (!current || conversationPaneLifetime(current) !== lifetime) return false;
  const params = intentFor(current);
  if (!params) return false;
  const context = contextFor(params.ref);
  const path = deriveCascadePath(params, context);
  const index = path.scopes.findIndex((scope) => scope.requestedRef === ref);
  if (index < 0) return false;
  // The scope keeps its position: only the rendered ref it names changes.
  const leaf = index === path.scopes.length - 1;
  const requested = path.scopes.map((scope, scopeIndex) => (scopeIndex === index ? resumedRef : scope.requestedRef));
  // An authoritative ancestry renders scopes no recorded edge names, so pin
  // them by re-encoding the whole path through the ancestry's delegate
  // identities; without a known ancestry, or when the ancestry cannot express
  // the chain, the remapped recorded edges carry every scope they name.
  const remapped = params.edges.map((edge) => ({
    ...edge,
    ownerRef: edge.ownerRef === ref ? resumedRef : edge.ownerRef,
    childRef: edge.childRef === ref ? resumedRef : edge.childRef,
  }));
  const edges = (context?.ancestryKnown ? ancestryEdges(context, params.ref, requested) : null) ?? remapped;
  const sourceResumed = params.source.type === "session" && refParam(params.source.params) === ref;
  const next: SessionZoomParams = {
    ...params,
    ref: leaf ? resumedRef : params.ref,
    // The rendered source conversation keeps rendering through its resumed
    // identity: the descriptor follows, so Return reopens the resumed
    // conversation instead of the superseded one.
    source: sourceResumed ? { ...params.source, params: { ...params.source.params, ref: resumedRef } } : params.source,
    edges,
  };
  // The acknowledgement is truthful only if the rendered path follows. A
  // rebuilt chain the derivation rejects would leave the column on the
  // superseded ref, so report the resume unapplied and let the caller retry
  // rather than clear it against a frame that never moved.
  const after = deriveCascadePath(next, contextFor(next.ref));
  const followed = leaf
    ? after.scopes[after.scopes.length - 1]?.requestedRef === resumedRef
    : after.scopes[index]?.requestedRef === resumedRef;
  if (!followed) return false;
  const selected = activeAgentColumn(current);
  if (!updateIntent(current, next)) return false;
  if (selected && selected !== params.ref)
    selectAgentColumn(current.id, selected === ref ? resumedRef : selected, false);
  if (sourceResumed) lifetime.adoptResumedSource(resumedRef);
  return true;
}
