// ModelSwitchTrigger: the app's one "the model label IS the button" control.
// A quiet trigger carrying the current model plus a small chevron, opening the
// SAME rich catalog picker every other model surface uses (ModelCatalogPanel:
// search over one always-expanded grouped list, capability/cost/context
// metadata, Recent, provider diagnostics in place) in the SAME shared floating
// Popover (widgets/popover, closeOnScroll={false}) - so opening it never
// shifts the row it sits in and a scroll never dismisses it.
//
// Value-controlled and presentational. It owns only the picker's transient
// state (open/loading/error/catalog) and nothing about WHOSE model it is: the
// caller supplies the label, the current qualified value, a loader, and what a
// pick means. The session's mid-turn switch (ModelSwitch) sends
// thread/model/set; the spawn pane records the choice for its next launch
// (panes/spawn/Spawn.tsx). Both get the identical affordance because it is the
// identical component, which is the whole point of issue #198.
//
// Ordinary picker rows offer models and nothing else: provider setup is not a
// model choice and never enters ModelCatalogPanel. After a failed, partial or empty
// read, a pane-level caller such as Spawn may compose one Connection settings
// recovery action outside the panel, handing off to its existing setup flow;
// no widget API owns provider setup.
//
// The picker's OVERLAY is viewport-selected (docs/web-ui/design-system.md §11):
// a floating Popover with the search combobox on desktop, the same catalog
// rows in a bottom Sheet with 48px tap targets and no search input on mobile.
// Chrome, not a pane: the "panes never ask am I mobile?" rule doesn't reach
// this component (SessionChrome's own openDetails already branches the same
// way).

import { friendlyLaunchErrorMessage, sessionActionHeadline } from "@evener/appwire-client";
import { useCallback, useEffect, useRef, useState } from "react";
import { useIsMobile } from "../../../shell/useIsMobile";
import {
  Button,
  type ModelCatalog,
  type ModelCatalogEntry,
  ModelCatalogPanel,
  PickerTrigger,
  Popover,
  Sheet,
} from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./modelswitch.module.css";

export interface ModelSwitchTriggerProps {
  /** The trigger's visible text. Usually the current qualified model id, but a
   * caller with no model chosen yet shows its own empty-value word instead
   * ("(default)", or a required-choice label) - which is why this is separate
   * from `value`. */
  label: string;
  /** The current qualified "provider/model" (or "" for none), passed straight
   * to the panel: it pre-fills the search field, marks the current row, and
   * scrolls it into view. */
  value: string;
  /** Loads the catalog on open; refresh bypasses a caller's cache after
   * connecting (including keyless checks with no auth notification).
   * Rejections are framed inside the panel rather than thrown away. */
  loadCatalog: (refresh?: boolean) => Promise<ModelCatalog>;
  /** Reports the chosen entry. The picker closes optimistically first, so a
   * caller whose own write fails surfaces that its own way (parity-m5-composer
   * §H: no rollback of an already-closed picker). */
  onPick: (entry: ModelCatalogEntry) => void;
  /** Opens the caller's existing connection settings flow when catalogue
   * recovery needs more than a read retry. Omitted where that connection is
   * not editable from this surface, such as a remote host. */
  onOpenConnection?: () => void;
  /** Changes when the caller learns its model list has newer data for the
   * same scope (the hub announced a refreshed list on evener/auth/updated),
   * or its owning source's availability moved. An open picker then reloads
   * in place: it keeps showing its list while the new one loads, swaps it in
   * when it lands, and keeps the old one if the reload fails. A loader change
   * that comes with a new key is the same kind of reload, not a scope change. */
  refreshKey?: unknown;
  disabled?: boolean;
  /** Stretch the trigger's slot box across what it was given instead of
   * hugging the label. The Popover path also stretches its own wrapper so the
   * panel anchors to the field; PickerTrigger owns the slot box on both
   * branches. Default false. */
  fill?: boolean;
  /** The caller's slot may squeeze this trigger: the button and value
   * truncate instead of reserving the model id's full width and widening the
   * row. Default false. */
  shrink?: boolean;
  /** The hub that OWNS this catalog is known unreachable (the caller's live
   * source state says so) while the caller's own connection stays up. The rows
   * on hand are that hub's snapshot, and a pick cannot reach it: the panel says
   * so and offers its retry instead of rows. Clearing it reloads, so a hub that
   * comes back is current again without reopening. */
  sourceUnavailable?: boolean;
  /** Visually-hidden action suffix for the trigger's accessible name. */
  actionLabel?: string;
  "data-testid"?: string;
  /** Hook for the visible label span, so a test can read the value without the
   * screen-reader suffix riding along in the button's own textContent. */
  valueTestId?: string;
}

const CLASS = {
  trigger: requireClass(styles.trigger, "modelswitch.module.css", "trigger"),
  value: requireClass(styles.value, "modelswitch.module.css", "value"),
  chevron: requireClass(styles.chevron, "modelswitch.module.css", "chevron"),
  triggerShrink: requireClass(styles.triggerShrink, "modelswitch.module.css", "triggerShrink"),
  popoverPanel: requireClass(styles.popoverPanel, "modelswitch.module.css", "popoverPanel"),
  sheetBody: requireClass(styles.sheetBody, "modelswitch.module.css", "sheetBody"),
};

// The session's own hub is away while this controller is not: the catalog in
// hand is that hub's snapshot, and a pick has nowhere to land until it returns.
const SOURCE_UNAVAILABLE_NOTICE = "This session's hub is offline, so its models can't be changed right now.";

export function ModelSwitchTrigger({
  label,
  value,
  loadCatalog,
  onPick,
  onOpenConnection,
  refreshKey,
  disabled = false,
  fill = false,
  shrink = false,
  sourceUnavailable = false,
  actionLabel = "change model",
  "data-testid": testId,
  valueTestId,
}: ModelSwitchTriggerProps) {
  const isMobile = useIsMobile();
  const [open, setOpen] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [catalog, setCatalog] = useState<ModelCatalog | null>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  // Generation guard for the catalog load below: every open - and every
  // loader-identity change under an OPEN picker (Spawn recreates loadCatalog
  // on cwd/harness/credential change) - starts a new load, and a SUPERSEDED
  // response must never overwrite the open picker: a dead request landing
  // after the fresh one would swap the visible list out from under the user.
  const loadGenerationRef = useRef(0);
  // The loader that started the current generation. A new identity while the
  // picker is open means a new scope: the effect below restarts the load
  // against it rather than letting the old scope's in-flight request win.
  const loadedLoaderRef = useRef(loadCatalog);
  // The refreshKey the current list reflects; a new one under an open picker
  // is newer data for the same scope, reloaded in place.
  const loadedRefreshKeyRef = useRef(refreshKey);

  // Stable across renders (refs + setState only), so the scope-change
  // effect below can honestly depend on it without re-running every render.
  const startLoad = useCallback(
    async (
      generation: number,
      loader: ModelSwitchTriggerProps["loadCatalog"],
      refresh?: boolean,
      inPlace = false,
    ): Promise<void> => {
      if (!inPlace) {
        setError(null);
        setLoading(true);
      }
      try {
        const loaded = await loader(refresh);
        if (loadGenerationRef.current !== generation) return;
        // A one-model installation can list the exact same option twice.
        // Keep the provider row and its capability metadata in that case.
        const only = loaded.models[0];
        const recent = loaded.recent[0];
        const duplicate =
          only &&
          recent &&
          loaded.models.length === 1 &&
          loaded.recent.length === 1 &&
          only.provider === recent.provider &&
          only.model === recent.model &&
          !recent.warnings?.length;
        setCatalog(duplicate ? { ...loaded, recent: [] } : loaded);
      } catch (err) {
        if (loadGenerationRef.current !== generation) return;
        // A reload in place that fails says nothing new: the list on screen
        // stays.
        if (inPlace) return;
        // Not sessionActionError: that composes its detail from errorText, which
        // is the RAW rejection text - fine for a WireError (the hub wrote it for
        // a person) but not for AppwireClient's own internal "cannot call ...
        // while state is closed" rejections, which is exactly what a
        // mid-teardown model/list lands here. Same headline rule
        // (sessionActionHeadline), friendlyLaunchErrorMessage detail instead -
        // it also replaces the daemon-missing family's raw launch-check text
        // with actionable copy (T3).
        const headline = sessionActionHeadline("Couldn't load models", err);
        setError(`${headline}: ${friendlyLaunchErrorMessage(err)}`);
      } finally {
        // A superseded load clears neither the fresh load's spinner nor its
        // result: without this, a dead request landing mid-fresh-load drops
        // the loading state while the panel still has nothing to show.
        if (loadGenerationRef.current === generation) setLoading(false);
      }
    },
    [],
  );

  // The Popover path's FocusScope is opted out of focus management
  // (autoFocus={false}) so the panel's input can own focus and its selection -
  // which makes restoring focus to the trigger on close this component's job.
  // The Sheet path's FocusScope keeps its default focus management (first
  // tabbable option in, restore on close), so only the Popover path needs this.
  function openPicker(refresh?: boolean): void {
    if (disabled) return;
    const generation = loadGenerationRef.current + 1;
    loadGenerationRef.current = generation;
    loadedLoaderRef.current = loadCatalog;
    setOpen(true);
    void startLoad(generation, loadCatalog, refresh);
  }

  // A new loader identity under an OPEN picker is a scope change (Spawn's
  // cwd/harness/credential switch): restart the load against it so the old
  // scope's in-flight request can neither populate the panel nor clobber
  // the fresh catalog. Closed, the bump alone invalidates the dead request.
  // A new refreshKey is newer data for the same scope: an open picker with a
  // list on screen reloads in place, bypassing the caller's cache. The list is
  // on screen only once a load has settled without an error: while a full
  // load runs, or after one failed, there is nothing for a reload to keep.
  const listShown = catalog !== null && !loading && error === null;
  // A withheld list is not on screen either: while the owning source is
  // unavailable the panel shows the notice, so the source's return must be a
  // full read. If that read fails, the picker reports it with Retry instead of
  // restoring rows a pick could not have landed.
  const wasSourceUnavailable = useRef(sourceUnavailable);
  useEffect(() => {
    const restored = wasSourceUnavailable.current && !sourceUnavailable;
    wasSourceUnavailable.current = sourceUnavailable;
    const refreshed = refreshKey !== loadedRefreshKeyRef.current;
    if (loadCatalog === loadedLoaderRef.current && !refreshed && !restored) return;
    loadedLoaderRef.current = loadCatalog;
    loadedRefreshKeyRef.current = refreshKey;
    loadGenerationRef.current += 1;
    if (!open) return;
    if (refreshed && listShown && !restored) {
      void startLoad(loadGenerationRef.current, loadCatalog, true, true);
    } else {
      // Newer data still bypasses the caller's cache when there is no list
      // to keep; a scope change alone reads through it.
      void startLoad(loadGenerationRef.current, loadCatalog, refreshed || restored || undefined);
    }
  }, [loadCatalog, refreshKey, open, listShown, startLoad, sourceUnavailable]);
  function closePicker(): void {
    setOpen(false);
    if (!isMobile) triggerRef.current?.focus();
  }

  function handlePick(entry: ModelCatalogEntry): void {
    // Optimistic close (no rollback on failure) - matches the legacy picker's
    // own convention (parity-m5-composer.md §H): "Selecting a model closes the
    // picker immediately... a rejection surfaces as a toast, with no rollback
    // of the (already-closed) picker."
    closePicker();
    onPick(entry);
  }

  function retryCatalog(): void {
    const generation = loadGenerationRef.current + 1;
    loadGenerationRef.current = generation;
    loadedLoaderRef.current = loadCatalog;
    // Keep healthy choices usable while retrying a partial provider failure.
    const keepModels = listShown && (catalog.models.length > 0 || catalog.recent.length > 0);
    void startLoad(generation, loadCatalog, true, keepModels);
  }

  function openConnection(): void {
    closePicker();
    onOpenConnection?.();
  }

  // The owning hub's absence outranks whatever the read on hand says: the rows
  // it would show belong to a hub a pick cannot reach, and the absence is a
  // live fact rather than a failed load, so it is reported without waiting for
  // one (and while a read it started is still out).
  const recoveryAvailable =
    sourceUnavailable ||
    (!loading &&
      (error !== null ||
        (catalog?.diagnostics?.length ?? 0) > 0 ||
        (catalog !== null && catalog.models.length === 0 && catalog.recent.length === 0)));
  const panel = (
    <>
      <ModelCatalogPanel
        loading={loading && !sourceUnavailable}
        error={sourceUnavailable ? SOURCE_UNAVAILABLE_NOTICE : error}
        // Only the rows on screen are choices: the panel's Enter path searches
        // the catalog it is given, so a hidden list must not arrive as one.
        catalog={sourceUnavailable || !listShown ? null : catalog}
        value={value}
        onPick={handlePick}
        variant={isMobile ? "sheet" : "default"}
      />
      {recoveryAvailable && (
        <div className={styles.recovery}>
          <Button variant="quiet" onClick={retryCatalog}>
            Retry models
          </Button>
          {onOpenConnection && (
            <Button variant="quiet" onClick={openConnection}>
              Connection settings
            </Button>
          )}
        </div>
      )}
    </>
  );

  // One trigger button, whichever overlay sits behind it: the visible control
  // must not change identity across the breakpoint, or the spawn pane's
  // phone-only trigger slot and the status row's chip would both re-mount on
  // a viewport crossing. PickerTrigger owns the one span around it on both
  // branches, so the row's direct-child sizing reaches the same shape here as
  // it does through Popover's wrapper.
  const triggerButton = (
    <PickerTrigger
      ref={triggerRef}
      open={open}
      onClick={() => {
        if (open) closePicker();
        else openPicker();
      }}
      // The desktop Popover holds a combobox/listbox picker; the mobile
      // branch opens the same catalog in a bottom Sheet, which is a dialog.
      ariaMode={isMobile ? "dialog" : "listbox"}
      actionLabel={actionLabel}
      value={label}
      fill={fill}
      classes={{
        trigger: shrink ? `${CLASS.trigger} ${CLASS.triggerShrink}` : CLASS.trigger,
        value: CLASS.value,
        chevron: CLASS.chevron,
      }}
      disabled={disabled}
      title={label}
      data-testid={testId}
      valueTestId={valueTestId}
    />
  );

  if (isMobile) {
    return (
      <>
        {triggerButton}
        <Sheet open={open} side="bottom" onClose={closePicker} title="Choose model">
          <div className={CLASS.sheetBody}>{panel}</div>
        </Sheet>
      </>
    );
  }

  return (
    <Popover
      open={open}
      onClose={closePicker}
      // The picker's own list scrolls, and whatever sits behind it scrolls
      // too: neither may dismiss a picker mid-interaction.
      closeOnScroll={false}
      // The panel's input owns focus and its own text selection - see
      // closePicker for why FocusScope must not manage focus here.
      autoFocus={false}
      stretchTrigger={fill}
      trigger={triggerButton}
    >
      <div className={CLASS.popoverPanel}>{panel}</div>
    </Popover>
  );
}
