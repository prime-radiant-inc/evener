import { useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { useStore } from "zustand";
import { useShallow } from "zustand/react/shallow";
import { m, spatialTransition, useReducedMotion } from "../../motion";
import { chromeStore } from "../../shell/chromeStore";
import { usePaneDocument } from "../../shell/paneDocument";
import { conversationPaneLifetime, type PaneLifetime } from "../../shell/paneLifetime";
import type { PaneProps } from "../../shell/paneRegistry";
import { isSinglePaneRoute } from "../../shell/singlePane";
import { useScopeTitle } from "../../shell/statusbar/ScopeCrumbs";
import { StatusBar } from "../../shell/statusbar/StatusBar";
import { deriveScope } from "../../shell/statusbar/statusScope";
import { activeAgentColumn, type OpenPaneRecord, requestPaneFocus, workspaceStore } from "../../shell/workspace";
import { navigationStore } from "../../stores/navigation/store";
import { useSessionActivity, useSubagentCounts } from "../../stores/sessionActivity";
import { useThreadsStore } from "../../stores/threads";
import { useTranscriptDisplayStore } from "../../stores/transcriptDisplay";
import { Button, Loader, PaneScaffold, Select, Skeleton } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import {
  ConversationBody,
  ConversationDeletedFace,
  type ConversationSeat,
  ConversationUnavailableFace,
  otherRetainedViewOf,
} from "../session/ConversationBody";
import { retainedConversationComposer } from "../session/composer/retainedComposer";
import { retainedTranscriptReadView } from "../session/transcript/transcriptReadView";
import { useConversationIdentity } from "../session/useConversationIdentity";
import {
  clearCascadeUserTransition,
  hasCascadeUserTransition,
  reconcileCascadeBinding,
  resumeCascadeScope,
  returnFromAgentCascade,
} from "./actions";
import { focusAgentColumn, focusReadingSurface, useAgentName } from "./agentName";
import { CascadeColumn } from "./CascadeColumn";
import { CascadeSpine } from "./CascadeSpine";
import { cascadeOrigin, cascadeOriginRef } from "./inspectionOrigin";
import { type CascadeScope, deriveCascadePath, phoneScopes, renderedScopes, type SessionZoomParams } from "./intent";
import { useSiblingControls } from "./SiblingControls";
import styles from "./zoom.module.css";

const CLASS = {
  body: requireClass(styles.body, "zoom.module.css", "body"),
  hint: requireClass(styles.hint, "zoom.module.css", "hint"),
  track: requireClass(styles.track, "zoom.module.css", "track"),
  column: requireClass(styles.column, "zoom.module.css", "column"),
  spine: requireClass(styles.spine, "zoom.module.css", "spine"),
};

function ScopeConversation({
  pane,
  lifetime,
  scope,
  parentRef,
  readable,
  leaf,
  selected,
  userTransition,
}: {
  pane: OpenPaneRecord;
  lifetime: PaneLifetime;
  scope: CascadeScope;
  parentRef?: string;
  readable: boolean;
  leaf: boolean;
  selected: boolean;
  userTransition: boolean;
}) {
  // Spines retain summary demand, not transcript or collection demand.
  const { snapshot } = useSessionActivity(scope.requestedRef);
  const subagents = useSubagentCounts(scope.requestedRef);
  const model = useThreadsStore(
    useShallow((state) => {
      const thread = state.threads.get(scope.requestedRef);
      return thread === undefined ? undefined : { imageSessionId: thread.imageSessionId };
    }),
  );
  // The scope's node describes the path's canonical session, but a ref the
  // canonical data does not describe yet - a column the resume driver just
  // moved onto a resumed ref, whose thread hydration precedes its activity
  // snapshot - must not fence-pop on the stale canonical identity. The
  // requested ref's own hydrated session (the wire Thread.sessionId the
  // model keeps as imageSessionId) is the truth for that window.
  const sessionId = snapshot?.context?.sessionId ?? model?.imageSessionId ?? scope.sessionId;
  const previous = lifetime.resolvedSessions.get(scope.requestedRef);
  const rebinding = sessionId !== undefined && previous !== undefined && previous !== sessionId;
  // A new thread image can arrive before its activity context. Keep its bytes
  // behind the identity fence until that context has retired the old suffix.
  const imageMatches = sessionId === undefined || model === undefined || model.imageSessionId === sessionId;
  const admitted = !rebinding && imageMatches;
  const view = retainedTranscriptReadView(
    lifetime,
    scope.requestedRef,
    scope.requestedRef === lifetime.sourceRef ? lifetime.sourceType : "cascade",
  );
  useLayoutEffect(() => {
    if (sessionId !== undefined) reconcileCascadeBinding(pane, scope.requestedRef, sessionId);
  }, [pane, scope.requestedRef, sessionId]);
  useLayoutEffect(() => {
    view.setReadable(readable && admitted);
    return () => view.setReadable(false);
  }, [view, readable, admitted]);

  const activity = deriveScope(navigationStore.getState(), scope.requestedRef, snapshot, subagents);
  // Folded conversations release their thread models. Retain the last
  // human-readable title for this column until its identity changes.
  const fallback = useScopeTitle(scope.requestedRef, scope.title, imageMatches);
  const label = snapshot?.context?.delegateName?.trim() || fallback;
  const last = useRef<{ id?: string; title: string } | null>(null);
  useLayoutEffect(() => {
    if (label !== scope.requestedRef && admitted) last.current = { id: sessionId, title: label };
  }, [label, scope.requestedRef, admitted, sessionId]);
  activity.leaf.title =
    label !== scope.requestedRef
      ? label
      : last.current && (!sessionId || last.current.id === sessionId)
        ? last.current.title
        : "Subagent";
  const title = activity.leaf.title;
  useEffect(() => {
    if (!readable) return;
    chromeStore.getState().setPaneTitleFor(pane.id, title);
    return () => chromeStore.getState().setPaneTitleFor(pane.id, null);
  }, [pane.id, readable, title]);
  const composer = (admitted ? retainedConversationComposer(lifetime, scope.requestedRef) : null) ?? null;
  const seat = useMemo<ConversationSeat>(
    () => ({
      readView: view,
      composerSource: composer,
      // The retained view's readable flag tracks this column's admission
      // and readability; a collapsed or retired scope stops remounting.
      keepViewRemount: () => view.readable,
      viewFallbackId: pane.id,
      // Keyboard scroll belongs to the drilled leaf alone: the dispatcher
      // runs same-action handlers in registration order until one accepts,
      // so a registration from the parent column would swallow every scroll
      // key aimed at the leaf.
      keyboardScrollPaneId: leaf ? pane.id : null,
      // The host pane owns focus: a mounting column conversation never
      // autofocuses its composer — the user taps in, or the pane's own
      // focus plumbing acts.
      focused: false,
      // A resumed conversation replaces its path entry in place; a cascade
      // column has no route of its own to navigate. The seat declares the
      // fallback session menu so the conversation's own gate can render it in
      // the one state whose only recovery it carries - a local notLoaded
      // snapshot whose composer shows no card, and so no menu of its own -
      // exactly as a standalone pane does. Every other state keeps its menu
      // through the composer or the column's activity chrome, and the gate
      // never fires there.
      onResumedIdentity: (resumedRef) => resumeCascadeScope(lifetime, scope.requestedRef, resumedRef),
      sessionMenu: true,
      openParent: parentRef
        ? () => {
            // A nested launch may own a separate tab alongside this inspector.
            // Focus that tab directly without rerouting the root conversation.
            const origin = cascadeOrigin(pane);
            if (origin && cascadeOriginRef(pane) === parentRef) {
              workspaceStore.getState().focusPane(origin.id);
              requestPaneFocus(origin.id);
            } else {
              focusAgentColumn(pane.id, parentRef);
            }
          }
        : undefined,
    }),
    [view, composer, leaf, pane, lifetime, scope.requestedRef, parentRef],
  );
  const siblings = useSiblingControls(
    pane.id,
    readable ? (parentRef ?? null) : null,
    scope.requestedRef,
    snapshot?.context?.ref,
  );
  const width = readable ? "auto" : "var(--agent-fold)";
  return (
    <m.section
      className={readable ? CLASS.column : CLASS.spine}
      data-testid={readable ? "cascade-column" : "cascade-spine"}
      data-scope-ref={scope.requestedRef}
      onKeyDown={siblings.onKeyDown}
      data-agent-pane={readable ? pane.id : undefined}
      tabIndex={readable ? -1 : undefined}
      data-leaf={leaf || undefined}
      aria-label={activity.leaf.title}
      initial={false}
      style={{ width }}
      animate={{ opacity: 1 }}
      transition={userTransition ? spatialTransition() : { duration: 0 }}
    >
      {readable ? (
        admitted ? (
          <ConversationBody
            ref={scope.requestedRef}
            seat={seat}
            render={({ state, content, footer }) => (
              <CascadeColumn
                paneId={pane.id}
                scope={activity}
                selected={selected}
                siblings={siblings.controls}
                content={
                  state === "deleted" ? (
                    <ConversationDeletedFace />
                  ) : state === "loading" ? (
                    snapshot?.summaryState?.permanent && snapshot.summaryState.unavailable ? (
                      <ConversationUnavailableFace error={snapshot.summaryState.error} />
                    ) : (
                      <Loader label="Loading transcript" />
                    )
                  ) : (
                    content
                  )
                }
                conversationFooter={footer}
              />
            )}
          />
        ) : (
          <CascadeColumn
            paneId={pane.id}
            scope={activity}
            selected={selected}
            siblings={siblings.controls}
            content={<Skeleton />}
            conversationFooter={null}
          />
        )
      ) : (
        <CascadeSpine paneId={pane.id} scope={activity} requestedRef={scope.requestedRef} />
      )}
    </m.section>
  );
}

// Folded and hidden readers have no ConversationBody to carry their draft on resume.
function PausedIdentity({ lifetime, scopeRef }: { lifetime: PaneLifetime; scopeRef: string }) {
  useConversationIdentity(scopeRef, {
    replace: (ref) => resumeCascadeScope(lifetime, scopeRef, ref),
    hasOtherReaders: (ref) => otherRetainedViewOf(ref, lifetime.paneId),
  });
  return null;
}

// Keep hidden ancestry bound without loading its transcripts. Seed from the
// descendant context so even a replacement during the first read is detected.
function HiddenBindingObserver({
  pane,
  originRef,
  ancestrySessionId,
}: {
  pane: OpenPaneRecord;
  originRef: string;
  ancestrySessionId: string | undefined;
}) {
  const { snapshot } = useSessionActivity(originRef);
  const sessionId = snapshot?.context?.sessionId ?? ancestrySessionId;
  useLayoutEffect(() => {
    if (sessionId !== undefined) reconcileCascadeBinding(pane, originRef, sessionId);
  }, [pane, originRef, sessionId]);
  return null;
}

function AgentPathOption({ scope }: { scope: CascadeScope }) {
  const title = useScopeTitle(scope.requestedRef, scope.title);
  const name = useAgentName(scope.requestedRef) ?? title;
  return <option value={scope.requestedRef}>{name}</option>;
}

function subscribePathname(onStoreChange: () => void): () => void {
  window.addEventListener("popstate", onStoreChange);
  return () => window.removeEventListener("popstate", onStoreChange);
}

function isCurrentSinglePaneRoute(): boolean {
  return typeof window !== "undefined" && isSinglePaneRoute(window.location.pathname);
}

export default function Zoom({ paneId, focused }: PaneProps<SessionZoomParams>) {
  const pane = useStore(workspaceStore, (state) =>
    state.panes.find((record) => record.id === paneId && record.type === "sessionZoom"),
  );
  // workspaceStore updates pane.slot in place on promotion/demotion without
  // replacing the pane object, so subscribe to slot separately.
  const paneSlot = useStore(
    workspaceStore,
    (state) => state.panes.find((record) => record.id === paneId && record.type === "sessionZoom")?.slot,
  );
  const singlePaneRoute = useSyncExternalStore(subscribePathname, isCurrentSinglePaneRoute, () => false);
  const params = pane?.params as SessionZoomParams | undefined;
  const { snapshot } = useSessionActivity(params?.ref ?? null);
  const mobile = useTranscriptDisplayStore((state) => state.viewport === "mobile");
  const paneDocument = usePaneDocument();
  const detached = paneDocument !== document;
  const reducedMotion = useReducedMotion();
  const track = useRef<HTMLDivElement>(null);
  const [compact, setCompact] = useState(false);
  useLayoutEffect(() => {
    if (!track.current || mobile || detached || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(([entry]) => {
      if (entry) setCompact(entry.contentRect.width < 420);
    });
    observer.observe(track.current);
    return () => observer.disconnect();
  }, [mobile, detached]);
  const userTransition = params !== undefined && hasCascadeUserTransition(params);
  const choice = useStore(workspaceStore, (state) => {
    const record = state.panes.find((p) => p.id === paneId && p.type === "sessionZoom");
    return record ? activeAgentColumn(record) : null;
  });
  const fallbackTitle = useScopeTitle(choice ?? "", "Subagent");
  const selectedTitle = useAgentName(mobile || detached ? choice : null) ?? fallbackTitle;
  useEffect(() => {
    if (detached && focused) paneDocument.title = selectedTitle;
  }, [detached, focused, paneDocument, selectedTitle]);
  useLayoutEffect(() => {
    if (params && userTransition) {
      clearCascadeUserTransition(params);
      focusReadingSurface(paneId, params.ref);
    }
  }, [params, userTransition, paneId]);
  // A rail or browser-history return can unmount the initiating control.
  // Restore the reading target only if no control took focus during routing.
  useEffect(() => {
    if (!mobile && focused && choice) {
      focusReadingSurface(paneId, choice, true);
    }
  }, [mobile, focused, paneId, choice]);
  if (!pane || !params) return null;
  const lifetime = conversationPaneLifetime(pane);
  const path = deriveCascadePath(params, snapshot?.context ?? null);
  // Keep the full ancestry for identity and navigation, but display only
  // delegates below the conversation that opened this inspector.
  const originRef = cascadeOriginRef(pane);
  // Legacy in-place readers have no separate origin pane. Include the
  // source when selected without throwing away the descendant path.
  const renderedPath =
    !params.inspection && path.scopes[0]?.requestedRef === choice
      ? path.scopes
      : renderedScopes(path.scopes, originRef);
  const active = renderedPath.find((scope) => scope.requestedRef === choice);
  const scopes = mobile ? (active ? [active] : phoneScopes(path.scopes, renderedPath)) : renderedPath;
  const selectedRef = scopes.find((s) => s.requestedRef === choice)?.requestedRef ?? params.ref;
  // Ordinary desktop secondary inspectors dismiss via their Dockview tab close
  // button, and mobile dismisses via top-bar Back. Keep the in-pane Return
  // action on desktop whenever the host hides or cannot use tab close: legacy
  // saved in-place cascades (!params.inspection), inspectors seated in the
  // tabless main slot, and /thread/{ref} single-pane routes.
  const needsDesktopReturn = !mobile && (!params.inspection || paneSlot === "main" || singlePaneRoute);
  const desktopReturn = needsDesktopReturn ? (
    <Button variant="quiet" size="sm" onClick={() => returnFromAgentCascade(paneId)}>
      Return to previous view
    </Button>
  ) : undefined;
  return (
    <PaneScaffold
      paneId={paneId}
      focused={focused}
      mobileTitle={selectedTitle}
      publishTabTitle={false}
      scaffoldMarker="cascade"
      bodyScroll={false}
      actions={desktopReturn}
      edgeFooter={
        mobile ? undefined : (
          <StatusBar
            sessionRef={selectedRef}
            agentTreeRef={snapshot?.context?.rootRef || originRef || params.source.params.ref}
            paneId={paneId}
            leading={
              (detached || compact) && scopes.length > 1 ? (
                <Select
                  variant="quiet"
                  readout="Branch"
                  ariaLabel="Choose a level in this branch"
                  value={selectedRef}
                  onChange={(event) => focusAgentColumn(paneId, event.currentTarget.value)}
                >
                  {scopes.map((scope) => (
                    <AgentPathOption key={scope.requestedRef} scope={scope} />
                  ))}
                </Select>
              ) : (
                <span>
                  Agent {scopes.findIndex((s) => s.requestedRef === selectedRef) + 1} of {scopes.length}
                </span>
              )
            }
          />
        )
      }
    >
      {path.scopes
        .filter((scope) => !scopes.includes(scope))
        .map((scope) => (
          <HiddenBindingObserver
            key={scope.requestedRef}
            pane={pane}
            originRef={scope.requestedRef}
            ancestrySessionId={scope.sessionId}
          />
        ))}
      {path.scopes
        .filter((scope) => scope.requestedRef !== selectedRef)
        .map((scope) => (
          <PausedIdentity key={scope.requestedRef} lifetime={lifetime} scopeRef={scope.requestedRef} />
        ))}
      <div className={CLASS.body} data-compact-agent={compact || undefined} data-detached-agent={detached || undefined}>
        {!path.ancestryKnown && (
          <p className={CLASS.hint} data-testid="cascade-ancestry-incomplete">
            Earlier ancestry is incomplete
          </p>
        )}
        <div
          ref={track}
          className={CLASS.track}
          style={{ "--agent-fold": `min(40px, ${48 / Math.max(1, scopes.length - 1)}%)` } as React.CSSProperties}
        >
          {scopes.map((scope) => (
            <ScopeConversation
              key={scope.requestedRef}
              pane={pane}
              lifetime={lifetime}
              scope={scope}
              parentRef={renderedPath[renderedPath.indexOf(scope) - 1]?.requestedRef ?? originRef ?? undefined}
              readable={scope.requestedRef === selectedRef}
              leaf={scope.requestedRef === selectedRef}
              selected={scope.requestedRef === selectedRef}
              userTransition={userTransition && reducedMotion !== true}
            />
          ))}
        </div>
      </div>
    </PaneScaffold>
  );
}
