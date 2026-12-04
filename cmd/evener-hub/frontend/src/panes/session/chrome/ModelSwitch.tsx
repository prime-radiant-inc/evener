// ModelSwitch: the mid-session model switch. The control itself - the label as
// the trigger, the shared catalog picker in a floating popover - is
// ModelSwitchTrigger, which the spawn pane renders too (issue #198); this binds
// it to a thread: which model is current, whether the wire allows a switch, and
// what a pick DOES.
//
// The session's own hub supplies the catalog: provider instance names are
// local to that hub, just like the model change addressed to sessionRef.
//
// reasoningEffortLevels/supportsReasoning need no special handling here:
// StatusRow already re-renders from the live ThreadModel on every store
// change, so once thread/model/changed lands (appwire-client/typescript/
// reducer.ts's own case, which updates the reasoning ladder alongside
// modelProvider/model), the existing ReasoningEffortControl picks up the new
// model's profile for free.

import type { ThreadModel } from "@evener/appwire-client";
import { hostIdOf, isLocalHost, sessionActionError } from "@evener/appwire-client";
import { useCallback, useEffect, useRef, useState } from "react";
import { onConnectionNotification } from "../../../stores/connection";
import { modelCatalogUpdatedHost, threadsStore } from "../../../stores/threads";
import { type ModelCatalog, type ModelCatalogEntry, useToasts } from "../../../widgets";
import { modelListToCatalog } from "../../../widgets/modelCatalog/catalogClient";
import { ModelSwitchTrigger } from "./ModelSwitchTrigger";
import { modelIdentity, modelLabel } from "./statusFormat";
import { useSessionHost } from "./useSessionHost";

export interface ModelSwitchProps {
  sessionRef: string;
  model: ThreadModel;
  /** Whether the status row's compact slot may squeeze the trigger: forwarded
   * to ModelSwitchTrigger's shrink contract. */
  shrink?: boolean;
}

export function ModelSwitch({ sessionRef, model, shrink = false }: ModelSwitchProps) {
  const toasts = useToasts();

  // changeModel is the ONLY gate, and it is the wire's own answer: the hub
  // advertises it for a cold exited thread as well as a live one (cmd/evener-hub/
  // app_threadread.go's pastEntryThread) and resumes the session behind
  // thread/model/set when it has to (app_model.go's setThreadModelWithResume),
  // so a user never has to know whether their session is "running" to pick its
  // next model. A pick made while a turn runs is accepted and queued by the
  // session for the turn boundary (agent/session.go's SetModel queue path), so
  // the next turn - typically the message being typed - runs on it, and the
  // acceptance is published at once: thread/model/changed carries the queued
  // pick and thread/read names it, so this label reflects the pick immediately
  // the way an effort change does, while the running turn finishes on the
  // model it started with. A genuinely refused pick (unknown model,
  // unresolvable ref) still surfaces as a toast from handlePick. Gating on a
  // client-side turn predicate here made the client guess at an answer only
  // the daemon has, and it took the switch away from every cold session too.
  const disabled = !model.capabilities.changeModel;
  const currentModelLabel = modelLabel(model.modelProvider, model.model);
  // The picker marks its running row by the catalog's qualified id, so its
  // value must not collapse an equal pair the way the visible label does.
  const currentModelIdentity = modelIdentity(model);

  const host = hostIdOf(sessionRef);
  // The catalog belongs to the session's own hub, and the manifest's live
  // source state is the app's one answer for whether a remote hub can be
  // reached (the details pane and the rail read the same). A session on this
  // controller's own hub keeps its cache behavior untouched: `isLocalHost`
  // gates the whole unavailable path, so a local picker never revalidates.
  const owningSource = useSessionHost(sessionRef);
  const sourceUnavailable = !isLocalHost(host) && owningSource?.online === false;
  // An outage makes the snapshot in hand doubtful: the hub may have restarted
  // with a different catalog. Latch its return so the next read bypasses the
  // cache once, then normal caching resumes. An open picker's own recovery
  // reload settles the latch immediately; a shut one keeps it until it opens.
  const wasSourceUnavailable = useRef(sourceUnavailable);
  const revalidateNextRead = useRef(false);
  useEffect(() => {
    if (wasSourceUnavailable.current && !sourceUnavailable) revalidateNextRead.current = true;
    wasSourceUnavailable.current = sourceUnavailable;
  }, [sourceUnavailable]);
  const loadCatalog = useCallback(
    async (refresh?: boolean): Promise<ModelCatalog> => {
      // A refresh bypasses the caller's cache anyway, so it settles the
      // post-outage doubt too.
      const revalidate = refresh === true || revalidateNextRead.current;
      revalidateNextRead.current = false;
      return modelListToCatalog(
        // An unreachable owner's cached list is that hub's snapshot: it is
        // still the right hub's, but trusting it would offer rows a pick
        // cannot reach, so the open reads through it instead.
        await threadsStore.getState().listModels(host, revalidate || sourceUnavailable),
      );
    },
    [host, sourceUnavailable],
  );

  // The hub announces a refreshed model list on evener/auth/updated (it serves
  // a stale list at once and refreshes it behind the request), so an open
  // picker re-reads it in place rather than showing the old list until it is
  // reopened. The owning source's availability rides the same key: a peer
  // returning is new evidence for an open picker, which then reloads (from the
  // wire, not the snapshot) and offers its rows again.
  const [modelsRevision, setModelsRevision] = useState(0);
  useEffect(
    () =>
      onConnectionNotification((n) => {
        if (modelCatalogUpdatedHost(n) === host) setModelsRevision((revision) => revision + 1);
      }),
    [host],
  );

  async function handlePick(entry: ModelCatalogEntry): Promise<void> {
    try {
      await threadsStore.getState().setModel(sessionRef, entry.provider, entry.model);
    } catch (err) {
      toasts.push("error", sessionActionError("Couldn't change model", err));
    }
  }

  return (
    <ModelSwitchTrigger
      key={host}
      label={currentModelLabel}
      value={currentModelIdentity}
      disabled={disabled}
      loadCatalog={loadCatalog}
      refreshKey={`${modelsRevision}:${sourceUnavailable ? "offline" : "online"}`}
      sourceUnavailable={sourceUnavailable}
      onPick={(entry) => void handlePick(entry)}
      shrink={shrink}
      data-testid="model-switch-trigger"
      valueTestId="model-switch-value"
    />
  );
}
